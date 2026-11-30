package detect

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/idlistack/cli/internal/buildplan"
)

func TestDynamicResourceProfiles(t *testing.T) {
	// 1. Static site -> micro tier, HA replicas=2
	staticDir := t.TempDir()
	staticPlan := &buildplan.Plan{Provider: "static", Stack: "static"}
	ApplyDynamicResources(staticDir, staticPlan)
	if staticPlan.Resources.Tier != "micro" || staticPlan.Resources.Memory != "128Mi" || staticPlan.Resources.Storage != "1Gi" || staticPlan.Resources.Replicas != 2 {
		t.Fatalf("unexpected static resources: %+v", staticPlan.Resources)
	}

	// 2. Express API -> standard tier
	nodeDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(nodeDir, "package.json"), []byte(`{"dependencies":{"express":"^4.18.0"}}`), 0644)
	nodePlan := &buildplan.Plan{Provider: "node", Stack: "node"}
	ApplyDynamicResources(nodeDir, nodePlan)
	if nodePlan.Resources.Tier != "standard" || nodePlan.Resources.Memory != "384Mi" || nodePlan.Resources.CPU != "500m" {
		t.Fatalf("unexpected standard node resources: %+v", nodePlan.Resources)
	}

	// 3. Next.js app -> heavy tier
	nextDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(nextDir, "package.json"), []byte(`{"dependencies":{"next":"15.0.0","react":"19.0.0"}}`), 0644)
	nextPlan := &buildplan.Plan{Provider: "node", Stack: "node"}
	ApplyDynamicResources(nextDir, nextPlan)
	if nextPlan.Resources.Tier != "heavy" || nextPlan.Resources.Memory != "768Mi" || nextPlan.Resources.Storage != "2Gi" {
		t.Fatalf("unexpected heavy nextjs resources: %+v", nextPlan.Resources)
	}

	// 4. App with direct RWO volume -> replicas=1
	volPlan := &buildplan.Plan{Provider: "node", Volumes: []string{"/data"}}
	ApplyDynamicResources(nodeDir, volPlan)
	if volPlan.Resources.Replicas != 1 || volPlan.Resources.MaxReplicas != 1 {
		t.Fatalf("expected single replica for direct RWO volume app, got %+v", volPlan.Resources)
	}
}
