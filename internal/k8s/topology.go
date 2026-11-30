package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/idlistack/cli/internal/buildplan"
)

// ClusterTopology describes live schedulable worker nodes and available storage classes.
type ClusterTopology struct {
	WorkerCount int
	WorkerNames []string
	HasLonghorn bool
}

// DetectClusterTopology queries Kubernetes live so replicas and HA storage adapt automatically.
func DetectClusterTopology(ctx context.Context) ClusterTopology {
	return DetectClusterTopologyWithKubeconfig(ctx, "")
}

// DetectClusterTopologyWithKubeconfig queries Kubernetes using an explicit kubeconfig path when provided.
func DetectClusterTopologyWithKubeconfig(ctx context.Context, kubeconfigPath string) ClusterTopology {
	topo := ClusterTopology{WorkerCount: 1}
	runKubectl := func(args ...string) ([]byte, error) {
		if strings.TrimSpace(kubeconfigPath) != "" {
			args = append([]string{"--kubeconfig=" + kubeconfigPath}, args...)
		}
		return exec.CommandContext(ctx, "kubectl", args...).Output()
	}

	nodeOut, err := runKubectl("get", "nodes", "-o", "json")
	if err == nil {
		var nl struct {
			Items []struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					Unschedulable bool `json:"unschedulable"`
					Taints        []struct {
						Effect string `json:"effect"`
					} `json:"taints"`
				} `json:"spec"`
				Status struct {
					Conditions []struct {
						Type   string `json:"type"`
						Status string `json:"status"`
					} `json:"conditions"`
				} `json:"status"`
			} `json:"items"`
		}
		if json.Unmarshal(nodeOut, &nl) == nil {
			var workers []string
			for _, n := range nl.Items {
				if n.Spec.Unschedulable {
					continue
				}
				taintedNoSchedule := false
				for _, t := range n.Spec.Taints {
					if t.Effect == "NoSchedule" || t.Effect == "NoExecute" {
						taintedNoSchedule = true
						break
					}
				}
				if taintedNoSchedule {
					continue
				}
				isReady := false
				for _, c := range n.Status.Conditions {
					if c.Type == "Ready" && c.Status == "True" {
						isReady = true
						break
					}
				}
				if isReady {
					workers = append(workers, n.Metadata.Name)
				}
			}
			if len(workers) > 0 {
				topo.WorkerNames = workers
				topo.WorkerCount = len(workers)
			}
		}
	}

	scOut, err := runKubectl("get", "storageclass", "-o", "json")
	if err == nil {
		var scList struct {
			Items []struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			} `json:"items"`
		}
		if json.Unmarshal(scOut, &scList) == nil {
			for _, sc := range scList.Items {
				if sc.Metadata.Name == "longhorn" {
					topo.HasLonghorn = true
					break
				}
			}
		}
	}

	return topo
}

// ResolveReplicaPlan computes initial HA replicas and HPA maxReplicas dynamically from cluster workers.
func ResolveReplicaPlan(workerCount, configuredReplicas int, plan *buildplan.Plan, hasAppRWO bool) (int, int) {
	if hasAppRWO {
		return 1, 1
	}
	if configuredReplicas > 0 {
		maxR := configuredReplicas
		if plan != nil && plan.Resources.MaxReplicas > maxR {
			maxR = plan.Resources.MaxReplicas
		}
		return configuredReplicas, maxR
	}

	desired := 2
	maxR := 4
	if plan != nil {
		if plan.Resources.Replicas > 0 {
			desired = plan.Resources.Replicas
		}
		if plan.Resources.MaxReplicas > 0 {
			maxR = plan.Resources.MaxReplicas
		}
	}
	if workerCount < 1 {
		workerCount = 1
	}
	if desired > workerCount {
		desired = workerCount
	}
	if desired < 1 {
		desired = 1
	}
	if maxR < desired*2 {
		maxR = desired * 2
	}
	return desired, maxR
}

// WorkerSpreadYAML builds Kubernetes topologySpreadConstraints + podAntiAffinity to balance pods across workers.
func WorkerSpreadYAML(appName string, replicas int) string {
	if replicas < 2 {
		return ""
	}
	return fmt.Sprintf(`
      topologySpreadConstraints:
      - maxSkew: 1
        topologyKey: kubernetes.io/hostname
        whenUnsatisfiable: ScheduleAnyway
        labelSelector:
          matchLabels:
            app: %[1]s
      affinity:
        podAntiAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 100
            podAffinityTerm:
              labelSelector:
                matchLabels:
                  app: %[1]s
              topologyKey: kubernetes.io/hostname`, appName)
}

// BuildPDBAndHPAYAML builds a PodDisruptionBudget and HorizontalPodAutoscaler for HA apps.
func BuildPDBAndHPAYAML(appName, namespace string, minReplicas, maxReplicas int) string {
	if minReplicas < 2 {
		return ""
	}
	if maxReplicas < minReplicas {
		maxReplicas = minReplicas
	}
	return fmt.Sprintf(`---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: %[1]s-pdb
  namespace: %[2]s
spec:
  minAvailable: 1
  selector:
    matchLabels:
      app: %[1]s
---
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: %[1]s-hpa
  namespace: %[2]s
spec:
  scaleTargetRef:
    apiVersion: apps/v1
    kind: Deployment
    name: %[1]s
  minReplicas: %[3]d
  maxReplicas: %[4]d
  metrics:
  - type: Resource
    resource:
      name: cpu
      target:
        type: Utilization
        averageUtilization: 75
  - type: Resource
    resource:
      name: memory
      target:
        type: Utilization
        averageUtilization: 80
`, appName, namespace, minReplicas, maxReplicas)
}

// ResolveStorageSpec returns dynamic PVC size (no hardcoded 5Gi) and Longhorn StorageClass clause when available.
func ResolveStorageSpec(plan *buildplan.Plan, hasLonghorn bool) (string, string) {
	size := "1Gi"
	if plan != nil && strings.TrimSpace(plan.Resources.Storage) != "" {
		size = strings.TrimSpace(plan.Resources.Storage)
	}
	if envSz := strings.TrimSpace(os.Getenv("IDLISTACK_STORAGE_SIZE")); envSz != "" {
		size = envSz
	}
	scLine := ""
	if hasLonghorn {
		scLine = "\n  storageClassName: longhorn"
	}
	return size, scLine
}

// ResolvePlanQuantities extracts safe non-empty CPU/Memory requests and limits from a build plan.
func ResolvePlanQuantities(plan *buildplan.Plan) (cpuReq, memReq, cpuLim, memLim string) {
	cpuReq, memReq, cpuLim, memLim = "50m", "96Mi", "500m", "384Mi"
	if plan == nil {
		return
	}
	if plan.Resources.CPURequest != "" {
		cpuReq = plan.Resources.CPURequest
	} else if plan.Resources.CPU != "" {
		cpuReq = plan.Resources.CPU
	}
	if plan.Resources.MemoryRequest != "" {
		memReq = plan.Resources.MemoryRequest
	} else if plan.Resources.Memory != "" {
		memReq = plan.Resources.Memory
	}
	if plan.Resources.CPU != "" {
		cpuLim = plan.Resources.CPU
	}
	if plan.Resources.Memory != "" {
		memLim = plan.Resources.Memory
	}
	return
}

// ParseMemoryMi parses Kubernetes Mi/Gi strings into MiB for dynamic quota calculation.
func ParseMemoryMi(q string) int {
	q = strings.TrimSpace(q)
	if strings.HasSuffix(q, "Gi") {
		v, _ := strconv.Atoi(strings.TrimSuffix(q, "Gi"))
		if v > 0 {
			return v * 1024
		}
	}
	if strings.HasSuffix(q, "Mi") {
		v, _ := strconv.Atoi(strings.TrimSuffix(q, "Mi"))
		if v > 0 {
			return v
		}
	}
	return 384
}

// ParseCPUMillis parses Kubernetes CPU quantities (e.g. "250m", "1") into millicores.
func ParseCPUMillis(q string) int {
	q = strings.TrimSpace(q)
	if strings.HasSuffix(q, "m") {
		v, _ := strconv.Atoi(strings.TrimSuffix(q, "m"))
		if v > 0 {
			return v
		}
		return 250
	}
	v, _ := strconv.Atoi(q)
	if v > 0 {
		return v * 1000
	}
	return 250
}
