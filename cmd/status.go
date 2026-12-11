package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/fatih/color"
	"github.com/idlistack/cli/internal/auth"
	"github.com/idlistack/cli/internal/config"
	"github.com/idlistack/cli/internal/k8s"
	"github.com/idlistack/cli/internal/ui"
	"github.com/spf13/cobra"
)

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the current deployment status, pods, and service URL",
	Long:  `Displays the application's K3s deployment status, pods, and service URL directly in your terminal.`,
	RunE:  runStatus,
}

func init() {
}

func runStatus(cmd *cobra.Command, args []string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	cfg, err := config.Load(cwd)
	if err != nil {
		ui.Error("No idlistack.toml found.")
		return err
	}

	namespace, name := resolveTargetApp(cmd.Context(), cfg)

	ui.PrintBanner()
	fmt.Printf("  Project:   %s\n", color.CyanString(name))
	fmt.Printf("  Namespace: %s\n\n", namespace)

	deployCmd := auth.KubectlCommand(cmd.Context(), "get", "deployment", name, "-n", namespace, "-o", "json")
	out, err := deployCmd.Output()
	if err != nil {
		ui.Warn("No active deployment found")
		return nil
	}

	var deploy struct {
		Spec struct {
			Replicas int `json:"replicas"`
		} `json:"spec"`
		Status struct {
			ReadyReplicas int `json:"readyReplicas"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &deploy); err != nil {
		return fmt.Errorf("failed to parse deployment status: %w", err)
	}
	ready := deploy.Status.ReadyReplicas
	desired := deploy.Spec.Replicas

	statusText := color.GreenString("● Running")
	if ready == 0 {
		statusText = color.RedString("○ Down")
	} else if ready < desired {
		statusText = color.YellowString("◐ Deploying")
	}
	fmt.Printf("  Status: %s (%d/%d)\n", statusText, ready, desired)

	// Get URL via K3s Node IP and Service NodePort
	portCmd := auth.KubectlCommand(cmd.Context(), "get", "svc", name, "-n", namespace, "-o", `jsonpath={.spec.ports[0].nodePort}`)
	if portOut, err := portCmd.Output(); err == nil {
		nodePort := strings.TrimSpace(string(portOut))
		nodeIP := k8s.GetNodeIP(cmd.Context())
		if nodePort != "" {
			fmt.Printf("  URL:    %s\n", color.CyanString(fmt.Sprintf("http://%s:%s", nodeIP, nodePort)))
		}
	}

	fmt.Println()
	podsCmd := auth.KubectlCommand(cmd.Context(), "get", "pods", "-n", namespace, "-l", fmt.Sprintf("app=%s", name))
	podsCmd.Stdout = os.Stdout
	podsCmd.Stderr = os.Stderr
	_ = podsCmd.Run()

	return nil
}
