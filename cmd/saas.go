package cmd

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/idlistack/cli/internal/saas"
	"github.com/spf13/cobra"
)

var (
	saasListen        string
	saasDataDir       string
	saasBuildkit      string
	saasRegistry      string
	saasRegistryUser  string
	saasRegistryToken string
	saasDomain        string
	saasMaxApps       int
	saasInvite        string
	saasFrappeURL     string
	saasFrappeSite    string
	saasM2MSecret     string
)

var saasServeCmd = &cobra.Command{
	Use:    "saas-serve",
	Short:  "Run the IdliStack Multi-Tenant SaaS Control Plane API",
	Hidden: true,
	RunE:   runSaasServe,
}

func init() {
	saasServeCmd.Flags().StringVar(&saasListen, "listen", envOrDefault("SAAS_LISTEN", ":8080"), "HTTP listen address")
	saasServeCmd.Flags().StringVar(&saasDataDir, "data-dir", envOrDefault("SAAS_DATA_DIR", "/data"), "Persistent state directory")
	saasServeCmd.Flags().StringVar(&saasBuildkit, "buildkit", envOrDefault("SAAS_BUILDKIT_ADDR", "tcp://idlistack-buildkitd:1234"), "BuildKit daemon address")
	saasServeCmd.Flags().StringVar(&saasRegistry, "registry", envOrDefault("SAAS_REGISTRY", "10.20.20.197:30500"), "OCI registry host or repository (e.g. docker.io/messitebi/cli)")
	saasServeCmd.Flags().StringVar(&saasRegistryUser, "registry-user", os.Getenv("SAAS_REGISTRY_USER"), "OCI registry username for push/pull auth")
	saasServeCmd.Flags().StringVar(&saasRegistryToken, "registry-token", os.Getenv("SAAS_REGISTRY_TOKEN"), "OCI registry password/PAT for push/pull auth")
	saasServeCmd.Flags().StringVar(&saasDomain, "domain", envOrDefault("SAAS_APPS_DOMAIN", "16-179-218-223.sslip.io"), "Base wildcard domain for deployed apps")
	saasServeCmd.Flags().IntVar(&saasMaxApps, "max-apps", envIntOrDefault("SAAS_MAX_APPS_PER_USER", 5), "Maximum active apps per user")
	saasServeCmd.Flags().StringVar(&saasInvite, "invite-code", os.Getenv("SAAS_INVITE_CODE"), "Optional registration invite code")
	saasServeCmd.Flags().StringVar(&saasFrappeURL, "frappe-url", os.Getenv("SAAS_FRAPPE_URL"), "Frappe M2M identity server URL")
	saasServeCmd.Flags().StringVar(&saasFrappeSite, "frappe-site", envOrDefault("SAAS_FRAPPE_SITE", "fellowship"), "Frappe site Host header")
	saasServeCmd.Flags().StringVar(&saasM2MSecret, "m2m-secret", os.Getenv("SAAS_M2M_SECRET"), "Shared M2M secret between Control Plane and Frappe")
}

func envOrDefault(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envIntOrDefault(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func runSaasServe(cmd *cobra.Command, _ []string) error {
	srv, err := saas.NewServer(saas.ServerConfig{
		ListenAddr:     saasListen,
		DataDir:        saasDataDir,
		BuildkitAddr:   saasBuildkit,
		RegistryHost:   saasRegistry,
		RegistryUser:   saasRegistryUser,
		RegistryToken:  saasRegistryToken,
		AppsDomain:     saasDomain,
		MaxAppsPerUser: saasMaxApps,
		InviteCode:     saasInvite,
		FrappeURL:      saasFrappeURL,
		FrappeSite:     saasFrappeSite,
		M2MSecret:      saasM2MSecret,
	})
	if err != nil {
		return err
	}

	httpSrv := &http.Server{
		Addr:              saasListen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	fmt.Printf("IdliStack SaaS server listening on %s (domain=%s, registry=%s, registryAuth=%t, buildkit=%s, frappeM2M=%t)\n",
		saasListen, saasDomain, saasRegistry, saasRegistryUser != "" && saasRegistryToken != "", saasBuildkit, saasFrappeURL != "" && saasM2MSecret != "")
	return httpSrv.ListenAndServe()
}
