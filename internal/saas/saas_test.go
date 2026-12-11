package saas

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/idlistack/cli/internal/buildplan"
)

func TestStoreAuthAndApps(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	u, err := st.RegisterUser("Dev@Example.com", "secret123")
	if err != nil {
		t.Fatalf("RegisterUser: %v", err)
	}
	if _, err := st.RegisterUser("dev@example.com", "secret123"); err == nil {
		t.Fatal("expected duplicate registration to fail")
	}
	authU, err := st.AuthenticateUser("dev@example.com", "secret123")
	if err != nil || authU.ID != u.ID {
		t.Fatalf("AuthenticateUser failed: %v", err)
	}
	if _, err := st.AuthenticateUser("dev@example.com", "wrong"); err == nil {
		t.Fatal("expected wrong password to fail")
	}
	tok, err := st.IssueToken(u)
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	claims, err := st.VerifyToken(tok)
	if err != nil || claims.Sub != u.ID || claims.Email != "dev@example.com" {
		t.Fatalf("VerifyToken failed: %v, claims=%+v", err, claims)
	}

	// Reload store from disk to ensure persistence across restarts
	st2, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	if _, err := st2.VerifyToken(tok); err != nil {
		t.Fatalf("persisted hmac key failed verification: %v", err)
	}
}

func TestExtractArchiveSafeBlocksTraversal(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "../../etc/evil", Mode: 0644, Size: 3, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("bad"))
	_ = tw.Close()
	_ = gz.Close()

	if err := ExtractArchiveSafe(buf.Bytes(), t.TempDir()); err == nil {
		t.Fatal("expected traversal path to be rejected")
	}
}

func TestSanitizeSlugAndNamespace(t *testing.T) {
	if got := SanitizeSlug("123_My_App!!"); got != "a-123-my-app" {
		t.Fatalf("unexpected slug: %s", got)
	}
	if ns := TenantNamespace("u12345678", "my-app"); ns != "saas-u12345678-my-app" {
		t.Fatalf("unexpected namespace: %s", ns)
	}
	if err := assertTenantNamespace("kube-system"); err == nil {
		t.Fatal("expected non-saas namespace rejection")
	}
}

func TestDetectAndPrepareDockerfile(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>Hi</h1>"), 0644)
	plan, df, _, err := DetectAndPrepareDockerfile(context.Background(), dir, 0)
	if err != nil {
		t.Fatalf("DetectAndPrepareDockerfile static: %v", err)
	}
	if plan.Port != 80 {
		t.Fatalf("expected static port 80, got %d", plan.Port)
	}
	content, _ := os.ReadFile(df)
	if !bytes.Contains(content, []byte("/usr/share/nginx/html")) {
		t.Fatalf("expected nginx html copy, got:\n%s", content)
	}

	// Verify explicit Go Dockerfile plan fallback helper
	goDf, goPort := generateDockerfileFromPlan(dir, &buildplan.Plan{Provider: "go", Port: 0})
	if goPort != 8080 || !bytes.Contains([]byte(goDf), []byte("CGO_ENABLED=0")) {
		t.Fatalf("unexpected go dockerfile:\n%s", goDf)
	}

	// Verify Node monorepo with client/ subpackage installs both root and client before build
	monoDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(monoDir, "package.json"), []byte(`{"name":"root-app","scripts":{"build":"npm --prefix client run build","start":"node server.js"}}`), 0644)
	_ = os.WriteFile(filepath.Join(monoDir, "package-lock.json"), []byte(`{}`), 0644)
	_ = os.MkdirAll(filepath.Join(monoDir, "client"), 0755)
	_ = os.WriteFile(filepath.Join(monoDir, "client", "package.json"), []byte(`{"name":"client-app","devDependencies":{"vite":"^6.0.0"}}`), 0644)
	monoDf, _ := generateDockerfileFromPlan(monoDir, &buildplan.Plan{Provider: "node", Runtime: "24.22.3", Port: 3000, BuildCmd: "npm run build", StartCmd: "npm start"})
	if !strings.Contains(monoDf, "FROM node:24-trixie-slim") {
		t.Fatalf("expected node:24-trixie-slim for Node 24 native GLIBC compatibility, got:\n%s", monoDf)
	}
	if legacyImg := resolveNodeBaseImage("18.20.0"); legacyImg != "node:18-bookworm-slim" {
		t.Fatalf("expected Node 18 fallback to bookworm-slim, got %s", legacyImg)
	}
	rootIdx := strings.Index(monoDf, "npm ci --include=dev || npm install --include=dev")
	clientIdx := strings.Index(monoDf, `cd "client" && (npm install --include=dev)`)
	buildIdx := strings.Index(monoDf, "RUN npm run build")
	if rootIdx < 0 || clientIdx < 0 || buildIdx < 0 || !(rootIdx < clientIdx && clientIdx < buildIdx) {
		t.Fatalf("expected root install -> client install -> npm run build, got:\n%s", monoDf)
	}

	// Verify Node workspace repo skips duplicate per-subdir installs
	wsDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(wsDir, "package.json"), []byte(`{"name":"ws-root","workspaces":["client"]}`), 0644)
	_ = os.MkdirAll(filepath.Join(wsDir, "client"), 0755)
	_ = os.WriteFile(filepath.Join(wsDir, "client", "package.json"), []byte(`{"name":"ws-client"}`), 0644)
	wsDf, _ := generateDockerfileFromPlan(wsDir, &buildplan.Plan{Provider: "node", Port: 3000, BuildCmd: "npm run build", StartCmd: "npm start"})
	if strings.Contains(wsDf, `cd "client"`) {
		t.Fatalf("workspace root should handle subpackages without redundant cd install:\n%s", wsDf)
	}

	// Verify Railpack PHP plan strips /start-container.sh and FrankenPHP env vars cleanly
	phpDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(phpDir, "index.php"), []byte("<?php echo 'ok';"), 0644)
	phpDf, phpPort := generateDockerfileFromPlan(phpDir, &buildplan.Plan{
		Provider: "php",
		Runtime:  "8.4.28",
		StartCmd: "/start-container.sh",
		Env: map[string]string{
			"OCTANE_SERVER": "frankenphp",
			"SERVER_NAME":   ":80",
			"APP_ENV":       "production",
		},
	})
	if phpPort != 80 {
		t.Fatalf("expected PHP port 80, got %d", phpPort)
	}
	if strings.Contains(phpDf, "start-container.sh") || strings.Contains(phpDf, "OCTANE_SERVER") {
		t.Fatalf("synthetic railpack script/env leaked into PHP Dockerfile:\n%s", phpDf)
	}
	if !strings.Contains(phpDf, "FROM php:8.4-apache") || !strings.Contains(phpDf, "a2enmod rewrite") || !strings.Contains(phpDf, "pdo_mysql") {
		t.Fatalf("expected hardened php:8.4-apache extensions/rewrite in Dockerfile:\n%s", phpDf)
	}

	// Verify Laravel / public docroot + composer detection
	larDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(larDir, "composer.json"), []byte(`{}`), 0644)
	_ = os.MkdirAll(filepath.Join(larDir, "public"), 0755)
	_ = os.WriteFile(filepath.Join(larDir, "public", "index.php"), []byte("<?php"), 0644)
	larDf, _ := generateDockerfileFromPlan(larDir, &buildplan.Plan{Provider: "php", Runtime: "8.4.28", StartCmd: "/start-container.sh"})
	if !strings.Contains(larDf, "composer install") || !strings.Contains(larDf, "/var/www/html/public") {
		t.Fatalf("expected composer install and public docroot:\n%s", larDf)
	}

	// Verify /start-container.sh synthetic command is also stripped for non-PHP stacks
	nodeSynthDf, _ := generateDockerfileFromPlan(dir, &buildplan.Plan{Provider: "node", StartCmd: "/start-container.sh"})
	if strings.Contains(nodeSynthDf, "start-container.sh") {
		t.Fatalf("synthetic start-container.sh leaked into Node Dockerfile:\n%s", nodeSynthDf)
	}

	// Verify pre-built docker-compose image (e.g. Vikunja) uses compose_vols + upstream image without overwriting ENTRYPOINT
	composeDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(composeDir, "db"), 0755)
	_ = os.WriteFile(filepath.Join(composeDir, "db", "vikunja.db"), []byte("sqlite"), 0644)
	_ = os.WriteFile(filepath.Join(composeDir, "docker-compose.yml"), []byte(`services:
  vikunja:
    image: vikunja/vikunja:2.3.0
    environment:
      VIKUNJA_SERVICE_PUBLICURL: http://localhost:3456/
      VIKUNJA_DATABASE_PATH: /db/vikunja.db
    ports:
      - "3456:3456"
    volumes:
      - ./files:/app/vikunja/files
      - ./db:/db
`), 0644)
	compPlan, compDfPath, generatedComp, compErr := DetectAndPrepareDockerfile(context.Background(), composeDir, 0)
	if compErr != nil {
		t.Fatalf("DetectAndPrepareDockerfile compose: %v", compErr)
	}
	if !generatedComp || compPlan.Port != 3456 || compPlan.Provider != "compose" {
		t.Fatalf("unexpected compose plan: %+v", compPlan)
	}
	compDfBytes, _ := os.ReadFile(compDfPath)
	compDf := string(compDfBytes)
	if strings.Contains(compDf, "node:22") || strings.Contains(compDf, "CMD ") {
		t.Fatalf("compose Dockerfile fell back to node or overwrote image entrypoint:\n%s", compDf)
	}
	if !strings.Contains(compDf, "FROM vikunja/vikunja:2.3.0") ||
		!strings.Contains(compDf, `COPY --from=compose_vols --chmod=0777 ["/compose_vols/0","/app/vikunja/files"]`) ||
		!strings.Contains(compDf, `COPY --from=compose_vols --chmod=0777 ["/compose_vols/1","/db"]`) ||
		!strings.Contains(compDf, `ENV VIKUNJA_DATABASE_PATH="/db/vikunja.db"`) ||
		!strings.Contains(compDf, "EXPOSE 3456") {
		t.Fatalf("unexpected compose Dockerfile output:\n%s", compDf)
	}

	// Verify subfolder Dockerfile (e.g. docker/Dockerfile) is honored rather than falling back
	subDfDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(subDfDir, "docker"), 0755)
	_ = os.WriteFile(filepath.Join(subDfDir, "docker", "Dockerfile"), []byte("FROM busybox\nEXPOSE 9090\n"), 0644)
	subPlan, subDfPath, subGen, subErr := DetectAndPrepareDockerfile(context.Background(), subDfDir, 0)
	if subErr != nil {
		t.Fatalf("DetectAndPrepareDockerfile subfolder Dockerfile: %v", subErr)
	}
	if subGen || !strings.HasSuffix(subDfPath, filepath.Join("docker", "Dockerfile")) || subPlan.Port != 9090 {
		t.Fatalf("expected subfolder docker/Dockerfile (port 9090, gen=false), got path=%s port=%d gen=%v", subDfPath, subPlan.Port, subGen)
	}
}

func TestFrappeM2MClientAndHealthMode(t *testing.T) {
	kubeCalls := 0
	mockKube := "apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    server: https://10.20.20.197:3026\n"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "fellowship" {
			t.Fatalf("expected Host=fellowship, got %q", r.Host)
		}
		if r.Header.Get("X-IdliStack-M2M-Key") != "m2m-secret-xyz" {
			http.Error(w, `{"message":"Forbidden"}`, http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "idli_cli.api.auth.m2m_register"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"message": map[string]interface{}{
					"token": "tok-123", "userId": "u11223344", "email": "alice@example.com", "role": "user",
				},
			})
		case strings.HasSuffix(r.URL.Path, "idli_cli.api.auth.m2m_verify"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"message": map[string]interface{}{
					"valid": true, "userId": "u11223344", "email": "alice@example.com", "role": "user",
				},
			})
		case strings.HasSuffix(r.URL.Path, "idli_cli.api.deploy.request_m2m_kubeconfig"):
			kubeCalls++
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"message": map[string]interface{}{
					"kubeconfig":         base64.StdEncoding.EncodeToString([]byte(mockKube)),
					"namespace":          "saas-u11223344-demo",
					"userId":             "u11223344",
					"expires_in_seconds": 600,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	srv, err := NewServer(ServerConfig{
		DataDir:   t.TempDir(),
		FrappeURL: ts.URL,
		M2MSecret: "m2m-secret-xyz",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	h := srv.Handler()
	regReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(`{"email":"alice@example.com","password":"password1"}`))
	regW := httptest.NewRecorder()
	h.ServeHTTP(regW, regReq)
	if regW.Code != http.StatusCreated || !strings.Contains(regW.Body.String(), "u11223344") {
		t.Fatalf("unexpected register response (%d): %s", regW.Code, regW.Body.String())
	}

	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthW := httptest.NewRecorder()
	h.ServeHTTP(healthW, healthReq)
	if !strings.Contains(healthW.Body.String(), "frappe+teleport-m2m") {
		t.Fatalf("expected frappe+teleport-m2m authMode in healthz: %s", healthW.Body.String())
	}

	// Verify RAM cache avoids extra M2M call for non-deploy reads while ensureNS=true refreshes
	kc1, err := srv.frappe.GetTenantKubeconfig(context.Background(), "u11223344", "tok-123", "demo", "demo", true, 5)
	if err != nil || !bytes.Contains(kc1, []byte("10.20.20.197:3026")) {
		t.Fatalf("GetTenantKubeconfig deploy: %v", err)
	}
	kc2, err := srv.frappe.GetTenantKubeconfig(context.Background(), "u11223344", "tok-123", "demo", "demo", false, 5)
	if err != nil || string(kc2) != string(kc1) {
		t.Fatalf("GetTenantKubeconfig cached read mismatch: %v", err)
	}
	if kubeCalls != 1 {
		t.Fatalf("expected 1 M2M kubeconfig call due to RAM cache, got %d", kubeCalls)
	}
}

func TestDynamicQuotaEnforcementAndM2MPrune(t *testing.T) {
	maxApps := 2
	activeApps := 2
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-IdliStack-M2M-Key") != "m2m-secret-xyz" {
			http.Error(w, `{"message":"Forbidden"}`, http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "idli_cli.api.auth.m2m_verify") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"message": map[string]interface{}{
					"valid":              true,
					"userId":             "u11223344",
					"email":              "alice@example.com",
					"role":               "user",
					"maxApps":            maxApps,
					"activeApps":         activeApps,
					"isCustomQuota":      true,
					"allowed_namespaces": []string{"saas-u11223344-app1", "saas-u11223344-app2"},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	srv, err := NewServer(ServerConfig{
		DataDir:        t.TempDir(),
		FrappeURL:      ts.URL,
		M2MSecret:      "m2m-secret-xyz",
		MaxAppsPerUser: 5,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	_ = srv.store.UpsertApp(&AppRecord{
		OwnerID:    "u11223344",
		OwnerEmail: "alice@example.com",
		AppName:    "app1",
		Slug:       "app1",
		Namespace:  "saas-u11223344-app1",
	})

	h := srv.Handler()

	// /api/v1/auth/me reflects Frappe dynamic quota (2/2) instead of static 5
	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer tok-123")
	meW := httptest.NewRecorder()
	h.ServeHTTP(meW, meReq)
	if meW.Code != http.StatusOK || !strings.Contains(meW.Body.String(), `"maxApps":2`) || !strings.Contains(meW.Body.String(), `"activeApps":2`) {
		t.Fatalf("expected dynamic quota 2/2 from /me, got (%d): %s", meW.Code, meW.Body.String())
	}

	// Deploying a 3rd app fails with 403 quota reached
	depReq := httptest.NewRequest(http.MethodPost, "/api/v1/deploy?name=app3", strings.NewReader("ignored"))
	depReq.Header.Set("Authorization", "Bearer tok-123")
	depW := httptest.NewRecorder()
	h.ServeHTTP(depW, depReq)
	if depW.Code != http.StatusForbidden || !strings.Contains(depW.Body.String(), "maximum 2 apps") {
		t.Fatalf("expected 403 quota error, got (%d): %s", depW.Code, depW.Body.String())
	}

	// M2M prune deletes user and apps cleanly, rejecting missing secret
	badPrune := httptest.NewRequest(http.MethodPost, "/api/v1/m2m/prune", strings.NewReader(`{"userId":"u11223344","deleteUser":true}`))
	badW := httptest.NewRecorder()
	h.ServeHTTP(badW, badPrune)
	if badW.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on bad M2M key, got %d", badW.Code)
	}

	okPrune := httptest.NewRequest(http.MethodPost, "/api/v1/m2m/prune", strings.NewReader(`{"userId":"u11223344","email":"alice@example.com","deleteUser":true}`))
	okPrune.Header.Set("X-IdliStack-M2M-Key", "m2m-secret-xyz")
	okW := httptest.NewRecorder()
	h.ServeHTTP(okW, okPrune)
	if okW.Code != http.StatusOK {
		t.Fatalf("expected 200 on prune, got (%d): %s", okW.Code, okW.Body.String())
	}
	if got := len(srv.store.ListUserApps("u11223344")); got != 0 {
		t.Fatalf("expected 0 apps after user prune, got %d", got)
	}
}

func TestRegistryNormalizationAndImageRef(t *testing.T) {
	u := &User{ID: "u11223344", Email: "Alice.Dev@example.com"}

	// 1. Docker Hub shared repo with explicit docker.io prefix
	h1, r1 := NormalizeRegistry("docker.io/messitebi/cli")
	if h1 != "docker.io" || r1 != "messitebi/cli" {
		t.Fatalf("unexpected normalize for docker.io/messitebi/cli: host=%s repo=%s", h1, r1)
	}
	ref1 := BuildImageRef("docker.io/messitebi/cli", u, "My_App", "20261209-141500")
	if ref1 != "docker.io/messitebi/cli:alice-dev-my-app-20261209-141500" {
		t.Fatalf("unexpected Docker Hub shared repo ref: %s", ref1)
	}
	if IsInsecureRegistryImageRef(ref1) {
		t.Fatalf("expected Docker Hub ref %s to use HTTPS (not insecure)", ref1)
	}

	// 2. Docker Hub shorthand without docker.io prefix
	ref2 := BuildImageRef("messitebi/cli", u, "demo", "20261209-141500")
	if ref2 != "docker.io/messitebi/cli:alice-dev-demo-20261209-141500" {
		t.Fatalf("unexpected shorthand ref: %s", ref2)
	}

	// 3. In-cluster IP registry remains backward-compatible and marked insecure
	ref3 := BuildImageRef("10.20.20.197:30500", u, "demo", "1765260000")
	if ref3 != "10.20.20.197:30500/saas-u11223344-demo:1765260000" {
		t.Fatalf("unexpected local registry ref: %s", ref3)
	}
	if !IsInsecureRegistryImageRef(ref3) {
		t.Fatalf("expected IP registry ref %s to be marked insecure", ref3)
	}

	// 4. Docker config.json generation for Docker Hub auth
	cfgBytes, err := BuildDockerConfigJSON("docker.io", "messitebi", "pat-xyz")
	if err != nil {
		t.Fatalf("BuildDockerConfigJSON: %v", err)
	}
	var cfg struct {
		Auths map[string]map[string]string `json:"auths"`
	}
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		t.Fatalf("unmarshal docker config: %v", err)
	}
	entry, ok := cfg.Auths["https://index.docker.io/v1/"]
	if !ok || entry["username"] != "messitebi" || entry["password"] != "pat-xyz" || entry["auth"] == "" {
		t.Fatalf("unexpected docker config auth entry: %+v", cfg.Auths)
	}
}

func TestFrappeM2MDeadlockRetryRedirectAndCLIGuard(t *testing.T) {
	var mu sync.Mutex
	verifyCalls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "idli_cli.api.auth.m2m_verify") {
			mu.Lock()
			verifyCalls++
			cur := verifyCalls
			mu.Unlock()
			if cur == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"exc_type":"QueryDeadlockError"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"message": map[string]interface{}{
					"valid": true, "userId": "u11223344", "email": "alice@example.com", "role": "user",
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	srv, err := NewServer(ServerConfig{
		DataDir:   t.TempDir(),
		FrappeURL: ts.URL,
		M2MSecret: "m2m-secret-xyz",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// Root "/" redirects to "/console?login=1" React app when Frappe M2M is configured
	rootReq := httptest.NewRequest(http.MethodGet, "/", nil)
	rootW := httptest.NewRecorder()
	h.ServeHTTP(rootW, rootReq)
	if rootW.Code != http.StatusFound || rootW.Header().Get("Location") != "/console?login=1" {
		t.Fatalf("expected 302 redirect to /console?login=1, got %d (%s)", rootW.Code, rootW.Header().Get("Location"))
	}

	// Concurrent /auth/me + /apps calls serialize per token, retry QueryDeadlockError, and succeed
	var wg sync.WaitGroup
	errs := make(chan string, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p := "/api/v1/auth/me"
			if idx%2 == 1 {
				p = "/api/v1/apps"
			}
			req := httptest.NewRequest(http.MethodGet, p, nil)
			req.Header.Set("Authorization", "Bearer tok-race")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				errs <- w.Body.String()
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent request failed after deadlock retry/cache: %s", e)
	}

	// Non-server Go Cobra CLI repo without Dockerfile must be rejected cleanly
	cliDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(cliDir, "go.mod"), []byte("module example.com/mycli\n\ngo 1.24\n"), 0644)
	_ = os.WriteFile(filepath.Join(cliDir, "main.go"), []byte("package main\nfunc main() { _ = cmd.Execute() }\n"), 0644)
	_ = os.MkdirAll(filepath.Join(cliDir, "cmd"), 0755)
	_ = os.WriteFile(filepath.Join(cliDir, "cmd", "root.go"), []byte("package cmd\nimport _ \"github.com/spf13/cobra\"\n"), 0644)
	if !isNonServerGoCLI(cliDir) {
		t.Fatal("expected Cobra CLI repo to be detected as non-server Go CLI")
	}

	// Standard Go HTTP server repo must still be allowed
	webDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(webDir, "main.go"), []byte("package main\nimport \"net/http\"\nfunc main() { _ = http.ListenAndServe(\":8080\", nil) }\n"), 0644)
	if isNonServerGoCLI(webDir) {
		t.Fatal("expected net/http Go server not to be flagged as CLI tool")
	}
}

func TestRegisterContractValidationAndCacheEviction(t *testing.T) {
	var mu sync.Mutex
	var lastRegPayload map[string]interface{}
	kubeCalls := 0
	verifyCalls := 0
	mockKube := "apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    server: https://10.20.20.197:3026\n"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "idli_cli.api.auth.m2m_register"):
			var p map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&p)
			mu.Lock()
			lastRegPayload = p
			mu.Unlock()
			email, _ := p["email"].(string)
			if email == "dup@example.com" {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"_server_messages":"[\"{\\\"message\\\": \\\"An account with email <strong>dup@example.com</strong> already exists. Please sign in.\\\"}\"]"}`))
				return
			}
			maxApps := 5
			if email == "zero@example.com" {
				maxApps = 0
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"message": map[string]interface{}{
					"token":      "new-tok-999",
					"userId":     "u99887766",
					"email":      email,
					"role":       "user",
					"maxApps":    maxApps,
					"activeApps": 0,
				},
			})
		case strings.HasSuffix(r.URL.Path, "idli_cli.api.auth.m2m_verify"):
			mu.Lock()
			verifyCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"message": map[string]interface{}{
					"valid": true, "userId": "u99887766", "email": "new@example.com", "role": "user", "maxApps": 5, "activeApps": 0,
				},
			})
		case strings.HasSuffix(r.URL.Path, "idli_cli.api.deploy.request_m2m_kubeconfig"):
			mu.Lock()
			kubeCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"message": map[string]interface{}{
					"kubeconfig":         base64.StdEncoding.EncodeToString([]byte(mockKube)),
					"namespace":          "saas-u99887766-demo",
					"userId":             "u99887766",
					"expires_in_seconds": 600,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	srv, err := NewServer(ServerConfig{
		DataDir:   t.TempDir(),
		FrappeURL: ts.URL,
		M2MSecret: "m2m-secret-xyz",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// Seed stale verify, kubeconfig, and store caches for u99887766
	if _, err := srv.frappe.Verify(context.Background(), "stale-tok"); err != nil {
		t.Fatalf("seed verify: %v", err)
	}
	if _, err := srv.frappe.GetTenantKubeconfig(context.Background(), "u99887766", "stale-tok", "demo", "demo", false, 5); err != nil {
		t.Fatalf("seed kubeconfig: %v", err)
	}
	_ = srv.store.UpsertApp(&AppRecord{OwnerID: "u99887766", OwnerEmail: "new@example.com", AppName: "stale", Slug: "stale", Namespace: "saas-u99887766-stale"})

	// 1. Validation errors before hitting Frappe
	badEmailReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(`{"email":"not-an-email","password":"password1"}`))
	badEmailW := httptest.NewRecorder()
	h.ServeHTTP(badEmailW, badEmailReq)
	if badEmailW.Code != http.StatusBadRequest || !strings.Contains(badEmailW.Body.String(), "invalid email") {
		t.Fatalf("expected invalid email 400, got (%d): %s", badEmailW.Code, badEmailW.Body.String())
	}

	shortPwReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(`{"email":"a@b.com","password":"123"}`))
	shortPwW := httptest.NewRecorder()
	h.ServeHTTP(shortPwW, shortPwReq)
	if shortPwW.Code != http.StatusBadRequest || !strings.Contains(shortPwW.Body.String(), "at least 6 characters") {
		t.Fatalf("expected short password 400, got (%d): %s", shortPwW.Code, shortPwW.Body.String())
	}

	// 2. Duplicate Frappe error propagates cleanly without HTML tags
	dupReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(`{"email":"dup@example.com","password":"password1"}`))
	dupW := httptest.NewRecorder()
	h.ServeHTTP(dupW, dupReq)
	if dupW.Code != http.StatusBadRequest || !strings.Contains(dupW.Body.String(), "already exists") || strings.Contains(dupW.Body.String(), "<strong>") {
		t.Fatalf("unexpected duplicate error (%d): %s", dupW.Code, dupW.Body.String())
	}

	// 3. Valid registration passes fullName, returns activeApps: 0, and evicts stale caches
	regReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(`{"email":" New@Example.com ","password":"password1","fullName":"  New User  "}`))
	regW := httptest.NewRecorder()
	h.ServeHTTP(regW, regReq)
	if regW.Code != http.StatusCreated {
		t.Fatalf("expected 201 on register, got (%d): %s", regW.Code, regW.Body.String())
	}
	var regResp map[string]interface{}
	if err := json.Unmarshal(regW.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("decode regResp: %v", err)
	}
	if regResp["email"] != "new@example.com" || regResp["activeApps"] != float64(0) || regResp["maxApps"] != float64(5) {
		t.Fatalf("unexpected regResp: %+v", regResp)
	}
	mu.Lock()
	gotFullName := lastRegPayload["full_name"]
	mu.Unlock()
	if gotFullName != "New User" {
		t.Fatalf("expected trimmed full_name 'New User', got %v", gotFullName)
	}
	if got := len(srv.store.ListUserApps("u99887766")); got != 0 {
		t.Fatalf("expected stale store apps evicted on register, got %d", got)
	}
	if _, err := srv.frappe.Verify(context.Background(), "stale-tok"); err != nil {
		t.Fatalf("re-verify failed: %v", err)
	}
	if _, err := srv.frappe.GetTenantKubeconfig(context.Background(), "u99887766", "new-tok-999", "demo", "demo", false, 5); err != nil {
		t.Fatalf("re-fetch kubeconfig failed: %v", err)
	}
	if verifyCalls != 2 || kubeCalls != 2 {
		t.Fatalf("expected stale verify & kubeconfig caches evicted (verifyCalls=%d, kubeCalls=%d)", verifyCalls, kubeCalls)
	}

	// 4. Explicit maxApps=0 returned from Frappe is preserved (not overwritten by default 5)
	zeroReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/register", strings.NewReader(`{"email":"zero@example.com","password":"password1"}`))
	zeroW := httptest.NewRecorder()
	h.ServeHTTP(zeroW, zeroReq)
	if zeroW.Code != http.StatusCreated || !strings.Contains(zeroW.Body.String(), `"maxApps":0`) || !strings.Contains(zeroW.Body.String(), `"activeApps":0`) {
		t.Fatalf("expected maxApps:0 and activeApps:0, got (%d): %s", zeroW.Code, zeroW.Body.String())
	}

	// 5. Standalone fallback DashboardHTML contains no API token copy UI
	standaloneSrv, err := NewServer(ServerConfig{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("standalone NewServer: %v", err)
	}
	uiReq := httptest.NewRequest(http.MethodGet, "/", nil)
	uiW := httptest.NewRecorder()
	standaloneSrv.Handler().ServeHTTP(uiW, uiReq)
	if uiW.Code != http.StatusOK || strings.Contains(uiW.Body.String(), "copyToken") || strings.Contains(uiW.Body.String(), "Copy API Token") {
		t.Fatalf("expected clean fallback HTML without API token UI, status=%d", uiW.Code)
	}
}
