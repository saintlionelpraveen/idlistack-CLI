package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/idlistack/cli/internal/config"
)

func TestRootSubcommandsRegistered(t *testing.T) {
	expected := []string{
		"login", "logout", "whoami", "auth",
		"init", "up", "down", "status", "logs", "env",
		"admin", "saas-serve", "tp-signer", "version",
	}
	cmds := make(map[string]bool)
	for _, c := range rootCmd.Commands() {
		cmds[c.Name()] = true
	}
	for _, name := range expected {
		if !cmds[name] {
			t.Errorf("expected command %q to be registered on rootCmd", name)
		}
	}
}

func TestResolveTargetAppAndGitignoreIdempotent(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent"))
	cfg := &config.Config{
		Project: config.ProjectConfig{Name: "My_Sample_App"},
		Deploy:  config.DeployConfig{Namespace: ""},
	}
	ns, app := resolveTargetApp(context.Background(), cfg)
	if ns != "idlistack-my-sample-app" || app != "my-sample-app" {
		t.Fatalf("unexpected resolveTargetApp result: ns=%q app=%q", ns, app)
	}

	dir := t.TempDir()
	appendIdlistackGitignore(dir)
	appendIdlistackGitignore(dir)
	raw, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		t.Fatalf("read .gitignore: %v", err)
	}
	if strings.Count(string(raw), ".idlistack.json") != 1 {
		t.Fatalf("expected .idlistack.json once in .gitignore, got:\n%s", string(raw))
	}
}
