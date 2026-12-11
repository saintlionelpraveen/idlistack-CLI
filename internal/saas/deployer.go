package saas

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/idlistack/cli/internal/buildplan"
	"github.com/idlistack/cli/internal/k8s"
)

// K8sManager deploys and manages isolated multi-tenant SaaS workloads in K3s.
type K8sManager struct {
	appsDomain    string
	frappe        *FrappeM2MClient
	maxApps       int
	registryUser  string
	registryToken string
	nsLocksMu     sync.Mutex
	nsLocks       map[string]*sync.Mutex
}

// NewK8sManagerWithM2M creates a K8s deployer backed by Frappe + Teleport M2M kubeconfigs.
func NewK8sManagerWithM2M(appsDomain string, frappe *FrappeM2MClient, maxApps int) *K8sManager {
	if maxApps <= 0 {
		maxApps = 5
	}
	return &K8sManager{
		appsDomain: strings.TrimSpace(appsDomain),
		frappe:     frappe,
		maxApps:    maxApps,
		nsLocks:    make(map[string]*sync.Mutex),
	}
}

// SetRegistryAuth configures credentials used to create tenant imagePullSecrets for private registries.
func (m *K8sManager) SetRegistryAuth(user, token string) {
	m.registryUser = strings.TrimSpace(user)
	m.registryToken = strings.TrimSpace(token)
}

func (m *K8sManager) kubectlCmd(ctx context.Context, kcPath string, args ...string) *exec.Cmd {
	if kcPath != "" {
		args = append([]string{"--kubeconfig=" + kcPath}, args...)
	}
	return exec.CommandContext(ctx, "kubectl", args...)
}

func (m *K8sManager) withKubeconfig(ctx context.Context, userID, authToken, appName, slug string, ensureNS bool, fn func(kcPath string) error, maxAppsOverride ...int) error {
	if m.frappe == nil {
		return fn("")
	}
	effMax := m.maxApps
	if len(maxAppsOverride) > 0 && maxAppsOverride[0] >= 0 {
		effMax = maxAppsOverride[0]
	}
	kcBytes, err := m.frappe.GetTenantKubeconfig(ctx, userID, authToken, appName, slug, ensureNS, effMax)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "idli-tp-kc-*.yaml")
	if err != nil {
		return fmt.Errorf("create temp kubeconfig: %w", err)
	}
	tmpPath := f.Name()
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if _, err := f.Write(kcBytes); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	_ = f.Close()
	defer func() {
		if info, sErr := os.Stat(tmpPath); sErr == nil {
			_ = os.WriteFile(tmpPath, make([]byte, info.Size()), 0600)
		}
		_ = os.Remove(tmpPath)
	}()
	return fn(tmpPath)
}

func (m *K8sManager) lockNamespace(ns string) func() {
	m.nsLocksMu.Lock()
	mu, ok := m.nsLocks[ns]
	if !ok {
		mu = &sync.Mutex{}
		m.nsLocks[ns] = mu
	}
	m.nsLocksMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

var nonSlugRe = regexp.MustCompile(`[^a-z0-9-]+`)
var multiDashRe = regexp.MustCompile(`-+`)

// SanitizeSlug normalizes any app name into a DNS-1123 label starting with a letter/digit.
func SanitizeSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "_", "-")
	s = nonSlugRe.ReplaceAllString(s, "-")
	s = multiDashRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 26 {
		s = strings.TrimRight(s[:26], "-")
	}
	if s == "" {
		s = "app"
	}
	// Ensure host doesn't start with digits that could confuse sslip.io parser
	if s[0] >= '0' && s[0] <= '9' {
		s = "a-" + s
		if len(s) > 26 {
			s = strings.TrimRight(s[:26], "-")
		}
	}
	return s
}

// TenantNamespace returns the isolated Kubernetes namespace for a user+app.
func TenantNamespace(userID, appSlug string) string {
	return fmt.Sprintf("saas-%s-%s", userID, appSlug)
}

// PublicHost returns the Edge HTTP host for a tenant app.
func (m *K8sManager) PublicHost(userID, appSlug string) string {
	return fmt.Sprintf("%s-%s.%s", appSlug, userID, m.appsDomain)
}

func assertTenantNamespace(ns string) error {
	if !strings.HasPrefix(ns, "saas-") || len(ns) < 8 || strings.ContainsAny(ns, "/ \t\n") {
		return fmt.Errorf("refusing operation on non-tenant namespace %q", ns)
	}
	return nil
}

func yamlQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// DeployParams defines the inputs for deploying a tenant app into K3s.
type DeployParams struct {
	User      *User
	AuthToken string
	AppName   string
	Slug      string
	ImageRef  string
	Plan      *buildplan.Plan
	Env       map[string]string
	LogFn     func(string)
}

// Deploy creates/updates the isolated namespace, quotas, dependencies, deployment, service, and ingress.
func (m *K8sManager) Deploy(ctx context.Context, p DeployParams) (*AppRecord, error) {
	ns := TenantNamespace(p.User.ID, p.Slug)
	if err := assertTenantNamespace(ns); err != nil {
		return nil, err
	}
	unlock := m.lockNamespace(ns)
	defer unlock()

	host := m.PublicHost(p.User.ID, p.Slug)
	publicURL := "http://" + host
	port := p.Plan.Port
	if port <= 0 {
		port = 3000
	}

	if m.frappe != nil && p.LogFn != nil {
		p.LogFn("Authenticating with Frappe & requesting ephemeral Teleport M2M kubeconfig...")
	}

	maxAppsForDeploy := m.maxApps
	if p.User != nil && p.User.HasMaxApps {
		maxAppsForDeploy = p.User.MaxApps
	}

	var deployedReplicas int
	err := m.withKubeconfig(ctx, p.User.ID, p.AuthToken, p.AppName, p.Slug, true, func(kcPath string) error {
		if m.frappe == nil {
			// Wait cleanly if namespace is mid-deletion from a recent teardown
			for i := 0; i < 30; i++ {
				out, err := m.kubectlCmd(ctx, kcPath, "get", "ns", ns, "-o", "jsonpath={.status.phase}").Output()
				if err != nil {
					break
				}
				if strings.TrimSpace(string(out)) != "Terminating" {
					break
				}
				if i == 0 && p.LogFn != nil {
					p.LogFn("Waiting for previous namespace cleanup to finish...")
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(2 * time.Second):
				}
			}
		}

		topo := k8s.DetectClusterTopologyWithKubeconfig(ctx, kcPath)
		replicas, maxReplicas := k8s.ResolveReplicaPlan(topo.WorkerCount, 0, p.Plan, false)
		if p.User != nil && p.User.MaxReplicas > 0 {
			if maxReplicas > p.User.MaxReplicas {
				maxReplicas = p.User.MaxReplicas
			}
			if replicas > maxReplicas {
				replicas = maxReplicas
			}
			if replicas < 1 {
				replicas = 1
			}
		}
		deployedReplicas = replicas
		cpuReq, memReq, cpuLim, memLim := k8s.ResolvePlanQuantities(p.Plan)
		storageSize, storageClassClause := k8s.ResolveStorageSpec(p.Plan, topo.HasLonghorn)
		spreadYAML := k8s.WorkerSpreadYAML(p.Slug, replicas)

		needsPostgres, needsRedis := false, false
		for _, dep := range p.Plan.Dependencies {
			ld := strings.ToLower(dep)
			if strings.Contains(ld, "postgres") {
				needsPostgres = true
			}
			if strings.Contains(ld, "redis") {
				needsRedis = true
			}
		}

		// Compute dynamic namespace quota strictly from the detected app + dependency profile
		quotaPods := maxReplicas + 2
		quotaReqCPUm := maxReplicas*k8s.ParseCPUMillis(cpuReq) + 100
		quotaReqMemMi := maxReplicas*k8s.ParseMemoryMi(memReq) + 64
		quotaLimCPUm := maxReplicas*k8s.ParseCPUMillis(cpuLim) + 200
		quotaLimMemMi := maxReplicas*k8s.ParseMemoryMi(memLim) + 128
		quotaPVCs := 0
		quotaStorage := "0"
		if needsPostgres {
			quotaPods++
			quotaReqCPUm += 50
			quotaReqMemMi += 128
			quotaLimCPUm += 400
			quotaLimMemMi += 512
			quotaPVCs++
			quotaStorage = storageSize
		}
		if needsRedis {
			quotaPods++
			quotaReqCPUm += 25
			quotaReqMemMi += 32
			quotaLimCPUm += 200
			quotaLimMemMi += 256
		}
		if p.User != nil {
			if p.User.MaxCpuM > 0 {
				quotaLimCPUm = p.User.MaxCpuM
				if quotaReqCPUm > quotaLimCPUm {
					quotaReqCPUm = quotaLimCPUm * 6 / 10
					if quotaReqCPUm < 25 {
						quotaReqCPUm = minInt(25, quotaLimCPUm)
					}
				}
				if replicas*k8s.ParseCPUMillis(cpuLim) > quotaLimCPUm {
					perPodCPU := quotaLimCPUm / maxInt(1, replicas)
					if perPodCPU < 25 {
						perPodCPU = 25
					}
					cpuLim = fmt.Sprintf("%dm", perPodCPU)
					if k8s.ParseCPUMillis(cpuReq) > perPodCPU {
						cpuReq = fmt.Sprintf("%dm", maxInt(10, perPodCPU/2))
					}
				}
			}
			if p.User.MaxMemMi > 0 {
				quotaLimMemMi = p.User.MaxMemMi
				if quotaReqMemMi > quotaLimMemMi {
					quotaReqMemMi = quotaLimMemMi * 6 / 10
					if quotaReqMemMi < 32 {
						quotaReqMemMi = minInt(32, quotaLimMemMi)
					}
				}
				if replicas*k8s.ParseMemoryMi(memLim) > quotaLimMemMi {
					perPodMem := quotaLimMemMi / maxInt(1, replicas)
					if perPodMem < 32 {
						perPodMem = 32
					}
					memLim = fmt.Sprintf("%dMi", perPodMem)
					if k8s.ParseMemoryMi(memReq) > perPodMem {
						memReq = fmt.Sprintf("%dMi", maxInt(16, perPodMem/2))
					}
				}
			}
			if p.User.MaxStorageGi > 0 {
				quotaStorage = fmt.Sprintf("%dGi", p.User.MaxStorageGi)
				if needsPostgres && k8s.ParseMemoryMi(storageSize) > p.User.MaxStorageGi*1024 {
					storageSize = quotaStorage
				}
			}
		}

		if p.LogFn != nil {
			p.LogFn(fmt.Sprintf("Scheduling %d HA replica(s) (HPA max=%d) across %d worker(s) [%s]: cpu=%s/%s mem=%s/%s",
				replicas, maxReplicas, topo.WorkerCount, strings.Join(topo.WorkerNames, ","), cpuReq, cpuLim, memReq, memLim))
		}

		var manifests strings.Builder

		if m.frappe == nil {
			manifests.WriteString(fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %s
  labels:
    managed-by: idlistack-saas
    idlistack.io/tenant: %s
    idlistack.io/app: %s
---
`, ns, p.User.ID, p.Slug))
		}

		// 1. Dynamic ResourceQuota + LimitRange
		manifests.WriteString(fmt.Sprintf(`apiVersion: v1
kind: ResourceQuota
metadata:
  name: tenant-quota
  namespace: %s
spec:
  hard:
    pods: "%d"
    requests.cpu: "%dm"
    requests.memory: "%dMi"
    limits.cpu: "%dm"
    limits.memory: "%dMi"
    persistentvolumeclaims: "%d"
    requests.storage: "%s"
---
apiVersion: v1
kind: LimitRange
metadata:
  name: default-limits
  namespace: %s
spec:
  limits:
  - type: Container
    defaultRequest:
      cpu: %s
      memory: %s
    default:
      cpu: %s
      memory: %s
`, ns, quotaPods, quotaReqCPUm, quotaReqMemMi, quotaLimCPUm, quotaLimMemMi, quotaPVCs, quotaStorage, ns, cpuReq, memReq, cpuLim, memLim))

		mergedEnv := make(map[string]string)
		for k, v := range p.Plan.Env {
			if !isSyntheticEnvKey(k, v) {
				mergedEnv[k] = v
			}
		}
		if needsPostgres {
			dbPass := randomHex(10)
			manifests.WriteString(fmt.Sprintf(`---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: db
  namespace: %s
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app: db
  template:
    metadata:
      labels:
        app: db
    spec:
      automountServiceAccountToken: false
      containers:
      - name: postgres
        image: postgres:15-alpine
        imagePullPolicy: IfNotPresent
        env:
        - name: POSTGRES_USER
          value: appuser
        - name: POSTGRES_PASSWORD
          value: %s
        - name: POSTGRES_DB
          value: appdb
        ports:
        - containerPort: 5432
        readinessProbe:
          exec:
            command: ["pg_isready", "-U", "appuser"]
          initialDelaySeconds: 3
          periodSeconds: 3
        resources:
          requests:
            cpu: 50m
            memory: 128Mi
          limits:
            cpu: 400m
            memory: 512Mi
        volumeMounts:
        - name: pgdata
          mountPath: /var/lib/postgresql/data
      volumes:
      - name: pgdata
        persistentVolumeClaim:
          claimName: db-pvc
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: db-pvc
  namespace: %s
spec:
  accessModes:
  - ReadWriteOnce%s
  resources:
    requests:
      storage: %s
---
apiVersion: v1
kind: Service
metadata:
  name: db
  namespace: %s
spec:
  selector:
    app: db
  ports:
  - port: 5432
    targetPort: 5432
`, ns, yamlQuote(dbPass), ns, storageClassClause, storageSize, ns))
			mergedEnv["DATABASE_URL"] = fmt.Sprintf("postgres://appuser:%s@db:5432/appdb?sslmode=disable", dbPass)
			mergedEnv["PGHOST"] = "db"
			mergedEnv["PGPORT"] = "5432"
			mergedEnv["PGUSER"] = "appuser"
			mergedEnv["PGPASSWORD"] = dbPass
			mergedEnv["PGDATABASE"] = "appdb"
		}

		if needsRedis {
			manifests.WriteString(fmt.Sprintf(`---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: redis
  namespace: %s
spec:
  replicas: 1
  selector:
    matchLabels:
      app: redis
  template:
    metadata:
      labels:
        app: redis
    spec:
      automountServiceAccountToken: false
      containers:
      - name: redis
        image: redis:7-alpine
        imagePullPolicy: IfNotPresent
        ports:
        - containerPort: 6379
        resources:
          requests:
            cpu: 25m
            memory: 32Mi
          limits:
            cpu: 200m
            memory: 256Mi
---
apiVersion: v1
kind: Service
metadata:
  name: redis
  namespace: %s
spec:
  selector:
    app: redis
  ports:
  - port: 6379
    targetPort: 6379
`, ns, ns))
			mergedEnv["REDIS_URL"] = "redis://redis:6379"
			mergedEnv["REDIS_HOST"] = "redis"
			mergedEnv["REDIS_PORT"] = "6379"
		}

		// User custom env vars take priority
		for k, v := range p.Env {
			mergedEnv[k] = v
		}
		mergedEnv["PORT"] = fmt.Sprintf("%d", port)
		mergedEnv["HOST"] = "0.0.0.0"
		mergedEnv["HOSTNAME"] = "0.0.0.0"

		// 3. Env Secret
		manifests.WriteString(fmt.Sprintf(`---
apiVersion: v1
kind: Secret
metadata:
  name: %s-env
  namespace: %s
type: Opaque
stringData:
`, p.Slug, ns))
		envKeys := make([]string, 0, len(mergedEnv))
		for k := range mergedEnv {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)
		for _, k := range envKeys {
			manifests.WriteString(fmt.Sprintf("  %s: %s\n", k, yamlQuote(mergedEnv[k])))
		}

		imagePullSecretsSection := ""
		if m.registryUser != "" && m.registryToken != "" {
			if cfgJSON, cfgErr := BuildDockerConfigJSON(RegistryHostFromRef(p.ImageRef), m.registryUser, m.registryToken); cfgErr == nil {
				manifests.WriteString(fmt.Sprintf(`---
apiVersion: v1
kind: Secret
metadata:
  name: registry-pull-secret
  namespace: %s
type: kubernetes.io/dockerconfigjson
data:
  .dockerconfigjson: %s
`, ns, base64.StdEncoding.EncodeToString(cfgJSON)))
				imagePullSecretsSection = "\n      imagePullSecrets:\n      - name: registry-pull-secret"
			}
		}

		// 4. App Deployment (HA replicas + worker spread) + Service + Traefik Ingress + PDB/HPA
		manifests.WriteString(fmt.Sprintf(`---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    app: %[1]s
    managed-by: idlistack-saas
spec:
  replicas: %[3]d
  revisionHistoryLimit: 2
  selector:
    matchLabels:
      app: %[1]s
  template:
    metadata:
      labels:
        app: %[1]s
    spec:%[4]s
      automountServiceAccountToken: false%[12]s
      containers:
      - name: app
        image: %[5]s
        imagePullPolicy: IfNotPresent
        ports:
        - containerPort: %[6]d
        envFrom:
        - secretRef:
            name: %[1]s-env
        securityContext:
          allowPrivilegeEscalation: false
        resources:
          requests:
            cpu: %[7]s
            memory: %[8]s
          limits:
            cpu: %[9]s
            memory: %[10]s
        startupProbe:
          tcpSocket:
            port: %[6]d
          initialDelaySeconds: 1
          periodSeconds: 2
          failureThreshold: 30
          timeoutSeconds: 2
        readinessProbe:
          tcpSocket:
            port: %[6]d
          initialDelaySeconds: 1
          periodSeconds: 5
          timeoutSeconds: 2
        livenessProbe:
          tcpSocket:
            port: %[6]d
          initialDelaySeconds: 10
          periodSeconds: 15
          timeoutSeconds: 2
---
apiVersion: v1
kind: Service
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    app: %[1]s
spec:
  type: ClusterIP
  selector:
    app: %[1]s
  ports:
  - name: http
    port: 80
    targetPort: %[6]d
    protocol: TCP
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: %[1]s
  namespace: %[2]s
  labels:
    app: %[1]s
spec:
  ingressClassName: traefik
  rules:
  - host: %[11]s
    http:
      paths:
      - path: /
        pathType: Prefix
        backend:
          service:
            name: %[1]s
            port:
              number: 80
`, p.Slug, ns, replicas, spreadYAML, p.ImageRef, port, cpuReq, memReq, cpuLim, memLim, host, imagePullSecretsSection))

		if haYAML := k8s.BuildPDBAndHPAYAML(p.Slug, ns, replicas, maxReplicas); haYAML != "" {
			manifests.WriteString(haYAML)
		}

		if p.LogFn != nil {
			p.LogFn(fmt.Sprintf("Applying Kubernetes resources to isolated namespace %s via Teleport Proxy...", ns))
		}
		applyCmd := m.kubectlCmd(ctx, kcPath, "apply", "-f", "-")
		applyCmd.Stdin = strings.NewReader(manifests.String())
		if out, err := applyCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("kubectl apply failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}

		if p.LogFn != nil {
			p.LogFn("Waiting for container startup and readiness checks...")
		}
		rolloutCmd := m.kubectlCmd(ctx, kcPath, "rollout", "status", "deployment/"+p.Slug, "-n", ns, "--timeout=150s")
		if out, err := rolloutCmd.CombinedOutput(); err != nil {
			if p.LogFn != nil {
				p.LogFn(fmt.Sprintf("Rollout status: %s", strings.TrimSpace(string(out))))
				if logsOut, lErr := m.kubectlCmd(ctx, kcPath, "logs", "deployment/"+p.Slug, "-n", ns, "--tail=40").CombinedOutput(); lErr == nil && len(logsOut) > 0 {
					p.LogFn("--- Container Logs ---")
					for _, line := range strings.Split(strings.TrimSpace(string(logsOut)), "\n") {
						p.LogFn(line)
					}
				}
				if evtOut, eErr := m.kubectlCmd(ctx, kcPath, "get", "events", "-n", ns, "--sort-by=.lastTimestamp").CombinedOutput(); eErr == nil && len(evtOut) > 0 {
					p.LogFn("--- Recent Events ---")
					lines := strings.Split(strings.TrimSpace(string(evtOut)), "\n")
					if len(lines) > 10 {
						lines = lines[len(lines)-10:]
					}
					for _, line := range lines {
						p.LogFn(line)
					}
				}
			}
			return fmt.Errorf("deployment did not become ready within timeout")
		}
		return nil
	}, maxAppsForDeploy)
	if err != nil {
		return nil, err
	}

	rec := &AppRecord{
		OwnerID:      p.User.ID,
		OwnerEmail:   p.User.Email,
		AppName:      p.AppName,
		Slug:         p.Slug,
		Namespace:    ns,
		Host:         host,
		URL:          publicURL,
		Image:        p.ImageRef,
		Port:         port,
		Stack:        p.Plan.Stack,
		Framework:    p.Plan.Framework,
		Dependencies: p.Plan.Dependencies,
		Env:          p.Env,
	}
	if m.frappe != nil && p.AuthToken != "" {
		_ = m.frappe.RecordDeployment(ctx, p.AuthToken, rec, deployedReplicas, deployedReplicas)
	}
	return rec, nil
}

// AppStatusView combines stored metadata with live Kubernetes pod/replica state.
type AppStatusView struct {
	AppName     string            `json:"appName"`
	Slug        string            `json:"slug"`
	Namespace   string            `json:"namespace"`
	URL         string            `json:"url"`
	Host        string            `json:"host"`
	Stack       string            `json:"stack"`
	Framework   string            `json:"framework,omitempty"`
	Port        int               `json:"port"`
	Image       string            `json:"image"`
	Ready       int               `json:"readyReplicas"`
	Desired     int               `json:"desiredReplicas"`
	State       string            `json:"state"`
	UpdatedAt   time.Time         `json:"updatedAt"`
	EnvKeys     []string          `json:"envKeys,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Pods        []PodView         `json:"pods,omitempty"`
}

// PodView summarizes a single running pod inside a tenant namespace.
type PodView struct {
	Name   string `json:"name"`
	Phase  string `json:"phase"`
	Ready  string `json:"ready"`
	Node   string `json:"node"`
	Age    string `json:"age"`
}

// GetLiveStatus queries Kubernetes for live deployment and pod status.
func (m *K8sManager) GetLiveStatus(ctx context.Context, rec *AppRecord, includeEnv bool, authToken ...string) *AppStatusView {
	view := &AppStatusView{
		AppName:   rec.AppName,
		Slug:      rec.Slug,
		Namespace: rec.Namespace,
		URL:       rec.URL,
		Host:      rec.Host,
		Stack:     rec.Stack,
		Framework: rec.Framework,
		Port:      rec.Port,
		Image:     rec.Image,
		State:     "Unknown",
		UpdatedAt: rec.UpdatedAt,
	}
	for k := range rec.Env {
		view.EnvKeys = append(view.EnvKeys, k)
	}
	if includeEnv {
		view.Env = rec.Env
	}

	if err := assertTenantNamespace(rec.Namespace); err != nil {
		return view
	}

	tok := ""
	if len(authToken) > 0 {
		tok = authToken[0]
	}

	_ = m.withKubeconfig(ctx, rec.OwnerID, tok, rec.AppName, rec.Slug, false, func(kcPath string) error {
		out, err := m.kubectlCmd(ctx, kcPath, "get", "deployment", rec.Slug, "-n", rec.Namespace, "-o", "json").Output()
		if err != nil {
			view.State = "NotDeployed"
			return nil
		}
		var dep struct {
			Spec struct {
				Replicas int `json:"replicas"`
			} `json:"spec"`
			Status struct {
				ReadyReplicas int `json:"readyReplicas"`
			} `json:"status"`
		}
		if json.Unmarshal(out, &dep) == nil {
			view.Desired = dep.Spec.Replicas
			view.Ready = dep.Status.ReadyReplicas
			switch {
			case view.Desired == 0:
				view.State = "Stopped"
			case view.Ready >= view.Desired:
				view.State = "Running"
			case view.Ready == 0:
				view.State = "Deploying"
			default:
				view.State = "Degraded"
			}
		}

		pOut, err := m.kubectlCmd(ctx, kcPath, "get", "pods", "-n", rec.Namespace, "-l", "app="+rec.Slug, "-o", "json").Output()
		if err == nil {
			var pList struct {
				Items []struct {
					Metadata struct {
						Name              string    `json:"name"`
						CreationTimestamp time.Time `json:"creationTimestamp"`
					} `json:"metadata"`
					Spec struct {
						NodeName string `json:"nodeName"`
					} `json:"spec"`
					Status struct {
						Phase             string `json:"phase"`
						ContainerStatuses []struct {
							Ready bool `json:"ready"`
						} `json:"containerStatuses"`
					} `json:"status"`
				} `json:"items"`
			}
			if json.Unmarshal(pOut, &pList) == nil {
				for _, it := range pList.Items {
					readyCnt := 0
					for _, cs := range it.Status.ContainerStatuses {
						if cs.Ready {
							readyCnt++
						}
					}
					age := time.Since(it.Metadata.CreationTimestamp).Truncate(time.Second).String()
					view.Pods = append(view.Pods, PodView{
						Name:  it.Metadata.Name,
						Phase: it.Status.Phase,
						Ready: fmt.Sprintf("%d/%d", readyCnt, len(it.Status.ContainerStatuses)),
						Node:  it.Spec.NodeName,
						Age:   age,
					})
				}
			}
		}
		return nil
	})
	return view
}

// UpdateEnvSecret updates the app Secret and restarts the deployment so changes take effect.
func (m *K8sManager) UpdateEnvSecret(ctx context.Context, rec *AppRecord, newEnv map[string]string, authToken ...string) error {
	if err := assertTenantNamespace(rec.Namespace); err != nil {
		return err
	}
	merged := make(map[string]string)
	for k, v := range newEnv {
		merged[k] = v
	}
	merged["PORT"] = fmt.Sprintf("%d", rec.Port)
	merged["HOST"] = "0.0.0.0"
	merged["HOSTNAME"] = "0.0.0.0"

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %s-env
  namespace: %s
type: Opaque
stringData:
`, rec.Slug, rec.Namespace))
	envKeys := make([]string, 0, len(merged))
	for k := range merged {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		sb.WriteString(fmt.Sprintf("  %s: %s\n", k, yamlQuote(merged[k])))
	}

	tok := ""
	if len(authToken) > 0 {
		tok = authToken[0]
	}
	return m.withKubeconfig(ctx, rec.OwnerID, tok, rec.AppName, rec.Slug, false, func(kcPath string) error {
		applyCmd := m.kubectlCmd(ctx, kcPath, "apply", "-f", "-")
		applyCmd.Stdin = strings.NewReader(sb.String())
		if out, err := applyCmd.CombinedOutput(); err != nil {
			return fmt.Errorf("update secret: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		_ = m.kubectlCmd(ctx, kcPath, "rollout", "restart", "deployment/"+rec.Slug, "-n", rec.Namespace).Run()
		return nil
	})
}

// StreamLogs streams kubectl logs lines into logFn.
func (m *K8sManager) StreamLogs(ctx context.Context, rec *AppRecord, tail int, follow bool, logFn func(string), authToken ...string) error {
	if err := assertTenantNamespace(rec.Namespace); err != nil {
		return err
	}
	if tail <= 0 || tail > 1000 {
		tail = 100
	}
	args := []string{"logs", "deployment/" + rec.Slug, "-n", rec.Namespace, fmt.Sprintf("--tail=%d", tail)}
	if follow {
		args = append(args, "-f")
	}
	tok := ""
	if len(authToken) > 0 {
		tok = authToken[0]
	}
	return m.withKubeconfig(ctx, rec.OwnerID, tok, rec.AppName, rec.Slug, false, func(kcPath string) error {
		cmd := m.kubectlCmd(ctx, kcPath, args...)
		pr, pw := io.Pipe()
		cmd.Stdout = pw
		cmd.Stderr = pw
		if err := cmd.Start(); err != nil {
			pw.Close()
			pr.Close()
			return err
		}
		done := make(chan error, 1)
		go func() {
			err := cmd.Wait()
			pw.Close()
			done <- err
		}()
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 32*1024), 512*1024)
		for scanner.Scan() {
			logFn(scanner.Text())
		}
		pr.Close()
		return <-done
	})
}

// DeleteTenantNamespace removes the entire tenant app namespace asynchronously.
func (m *K8sManager) DeleteTenantNamespace(ctx context.Context, ns string, authArgs ...string) error {
	if err := assertTenantNamespace(ns); err != nil {
		return err
	}
	if m.frappe != nil {
		tok, slug := "", ""
		if len(authArgs) > 0 {
			tok = authArgs[0]
		}
		if len(authArgs) > 1 {
			slug = authArgs[1]
		}
		return m.frappe.TeardownNamespace(ctx, tok, slug, ns)
	}
	out, err := exec.CommandContext(ctx, "kubectl", "delete", "namespace", ns, "--wait=false", "--ignore-not-found").CombinedOutput()
	if err != nil {
		return fmt.Errorf("delete namespace %s: %v (%s)", ns, err, strings.TrimSpace(string(out)))
	}
	return nil
}
