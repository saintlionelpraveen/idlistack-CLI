package detect

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/idlistack/cli/internal/buildplan"
)

type resourceTierSpec struct {
	Tier          string
	CPURequest    string
	MemoryRequest string
	CPULimit      string
	MemoryLimit   string
	Storage       string
}

var tierProfiles = map[string]resourceTierSpec{
	"micro": {
		Tier:          "micro",
		CPURequest:    "25m",
		MemoryRequest: "32Mi",
		CPULimit:      "250m",
		MemoryLimit:   "128Mi",
		Storage:       "1Gi",
	},
	"standard": {
		Tier:          "standard",
		CPURequest:    "50m",
		MemoryRequest: "96Mi",
		CPULimit:      "500m",
		MemoryLimit:   "384Mi",
		Storage:       "1Gi",
	},
	"heavy": {
		Tier:          "heavy",
		CPURequest:    "100m",
		MemoryRequest: "256Mi",
		CPULimit:      "750m",
		MemoryLimit:   "768Mi",
		Storage:       "2Gi",
	},
}

// ApplyDynamicResources dynamically computes CPU, memory, storage, and HA replicas
// based on detected stack, framework, project dependency manifests, and attached volumes.
func ApplyDynamicResources(projectDir string, plan *buildplan.Plan) {
	if plan == nil {
		return
	}

	tier := inferWorkloadTier(projectDir, plan)
	spec := tierProfiles[tier]

	plan.Resources.Tier = spec.Tier
	plan.Resources.CPURequest = spec.CPURequest
	plan.Resources.MemoryRequest = spec.MemoryRequest
	plan.Resources.CPU = spec.CPULimit
	plan.Resources.Memory = spec.MemoryLimit
	plan.Resources.Storage = spec.Storage

	if envStorage := strings.TrimSpace(os.Getenv("IDLISTACK_STORAGE_SIZE")); envStorage != "" {
		plan.Resources.Storage = envStorage
	}

	// Stateful app pods that directly mount RWO volumes run 1 Recreate replica to prevent Multi-Attach;
	// stateless web/API/SPA apps run HA across workers with HPA enabled.
	if len(plan.Volumes) > 0 || len(plan.ComposeVolumes) > 0 {
		plan.Resources.Replicas = 1
		plan.Resources.MaxReplicas = 1
	} else {
		plan.Resources.Replicas = 2
		plan.Resources.MaxReplicas = 4
	}
}

func inferWorkloadTier(projectDir string, plan *buildplan.Plan) string {
	fw := strings.ToLower(plan.DetectedFramework + " " + plan.Framework)
	prov := strings.ToLower(plan.Provider)

	// Heavy full-stack / JVM / ML / CMS stacks
	for _, k := range []string{"next", "nuxt", "nest", "django", "frappe", "laravel", "spring", "java", "rust", "dotnet", "ghost", "wordpress"} {
		if strings.Contains(fw, k) || prov == k {
			return "heavy"
		}
	}

	// Inspect manifest dependencies on disk when available
	if projectDir != "" {
		if pkg := readLowerFile(filepath.Join(projectDir, "package.json")); pkg != "" {
			for _, dep := range []string{"\"next\"", "\"nuxt\"", "\"@nestjs/core\"", "\"puppeteer\"", "\"playwright\"", "\"sharp\"", "\"prisma\""} {
				if strings.Contains(pkg, dep) {
					return "heavy"
				}
			}
		}
		if req := readLowerFile(filepath.Join(projectDir, "requirements.txt")) + "\n" + readLowerFile(filepath.Join(projectDir, "pyproject.toml")); req != "" {
			for _, dep := range []string{"django", "torch", "tensorflow", "pandas", "scipy", "celery", "playwright"} {
				if strings.Contains(req, dep) {
					return "heavy"
				}
			}
		}
	}

	// Lightweight compiled or static workloads
	for _, k := range []string{"static", "staticfile", "nginx"} {
		if strings.Contains(fw, k) || prov == k || strings.Contains(plan.StartCmd, "Caddyfile") {
			return "micro"
		}
	}
	if prov == "go" || prov == "bun" || prov == "deno" {
		if len(plan.Dependencies) == 0 {
			return "micro"
		}
	}

	return "standard"
}

func readLowerFile(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.ToLower(string(data))
}
