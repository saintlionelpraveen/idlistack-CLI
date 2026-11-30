package cmd

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
)

var (
	tpSignerListen string
	tpSignerCfg    string
	tpSignerSecret string
)

var tpSignerCmd = &cobra.Command{
	Use:    "tp-signer",
	Short:  "Run internal M2M Teleport user & ephemeral kubeconfig signer",
	Hidden: true,
	RunE:   runTPSigner,
}

func init() {
	tpSignerCmd.Flags().StringVar(&tpSignerListen, "listen", envOrDefault("TP_SIGNER_LISTEN", ":3029"), "HTTP listen address")
	tpSignerCmd.Flags().StringVar(&tpSignerCfg, "teleport-config", envOrDefault("TELEPORT_CONFIG_FILE", "/etc/teleport/teleport.yaml"), "Teleport config path")
	tpSignerCmd.Flags().StringVar(&tpSignerSecret, "m2m-secret", os.Getenv("SAAS_M2M_SECRET"), "Shared M2M secret")
}

var (
	validEmailRe = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)
	validUIDRe   = regexp.MustCompile(`^u[0-9a-f]{8}$`)
)

type tpSignerServer struct {
	tctlBin   string
	tpConfig  string
	m2mSecret string
	userMu    sync.Mutex
}

func (s *tpSignerServer) requireM2M(w http.ResponseWriter, r *http.Request) bool {
	if s.m2mSecret == "" {
		http.Error(w, `{"error":"M2M secret not configured"}`, http.StatusInternalServerError)
		return false
	}
	got := strings.TrimSpace(r.Header.Get("X-IdliStack-M2M-Key"))
	if len(got) != len(s.m2mSecret) || subtle.ConstantTimeCompare([]byte(got), []byte(s.m2mSecret)) != 1 {
		http.Error(w, `{"error":"forbidden"}`, http.StatusForbidden)
		return false
	}
	return true
}

func (s *tpSignerServer) ensureTeleportUser(ctx context.Context, email, userID string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	userID = strings.ToLower(strings.TrimSpace(userID))
	if !validEmailRe.MatchString(email) {
		return fmt.Errorf("invalid email address")
	}
	if !validUIDRe.MatchString(userID) {
		return fmt.Errorf("invalid tenant userId")
	}

	userYAML := fmt.Sprintf(`kind: user
version: v2
metadata:
  name: %s
spec:
  roles:
  - idlistack-tenant-m2m
  traits:
    kubernetes_users:
    - saas-%s
`, email, userID)

	s.userMu.Lock()
	defer s.userMu.Unlock()

	cmd := exec.CommandContext(ctx, s.tctlBin, "--config", s.tpConfig, "create", "-f")
	cmd.Stdin = strings.NewReader(userYAML)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("tctl user upsert failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *tpSignerServer) signKubeconfig(ctx context.Context, email, kubeCluster string, ttlMin int) ([]byte, error) {
	if kubeCluster == "" {
		kubeCluster = "k3s-cluster"
	}
	if ttlMin < 5 || ttlMin > 15 {
		ttlMin = 10
	}
	f, err := os.CreateTemp("", "tp-sign-*.yaml")
	if err != nil {
		return nil, err
	}
	tmpPath := f.Name()
	_ = f.Chmod(0600)
	_ = f.Close()
	defer func() {
		if info, sErr := os.Stat(tmpPath); sErr == nil {
			_ = os.WriteFile(tmpPath, make([]byte, info.Size()), 0600)
		}
		_ = os.Remove(tmpPath)
	}()

	cmd := exec.CommandContext(ctx, s.tctlBin,
		"--config", s.tpConfig,
		"auth", "sign",
		"--user="+email,
		"--format=kubernetes",
		"--kube-cluster-name="+kubeCluster,
		fmt.Sprintf("--ttl=%dm", ttlMin),
		"--out="+tmpPath,
		"--overwrite",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("tctl auth sign failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return os.ReadFile(tmpPath)
}

func (s *tpSignerServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, s.tctlBin, "--config", s.tpConfig, "kube", "ls").CombinedOutput()
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"ok":false,"error":%q}`, strings.TrimSpace(string(out))), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	mux.HandleFunc("/v1/ensure-user", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		if !s.requireM2M(w, r) {
			return
		}
		var req struct {
			Email  string `json:"email"`
			UserID string `json:"userId"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		if err := s.ensureTeleportUser(ctx, req.Email, req.UserID); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	mux.HandleFunc("/v1/sign-kubeconfig", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		if !s.requireM2M(w, r) {
			return
		}
		var req struct {
			Email       string `json:"email"`
			UserID      string `json:"userId"`
			KubeCluster string `json:"kubeCluster"`
			TTLMinutes  int    `json:"ttlMinutes"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if err := s.ensureTeleportUser(ctx, req.Email, req.UserID); err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
			return
		}
		ttl := req.TTLMinutes
		if ttl < 5 || ttl > 15 {
			ttl = 10
		}
		raw, err := s.signKubeconfig(ctx, strings.ToLower(strings.TrimSpace(req.Email)), strings.TrimSpace(req.KubeCluster), ttl)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"kubeconfig":         base64.StdEncoding.EncodeToString(raw),
			"expires_in_seconds": ttl * 60,
		})
	})
	return mux
}

func runTPSigner(_ *cobra.Command, _ []string) error {
	tctl := "/usr/local/bin/tctl"
	if p, err := exec.LookPath("tctl.real"); err == nil {
		tctl = p
	} else if p, err := exec.LookPath("tctl"); err == nil {
		tctl = p
	}
	srv := &tpSignerServer{
		tctlBin:   tctl,
		tpConfig:  tpSignerCfg,
		m2mSecret: strings.TrimSpace(tpSignerSecret),
	}
	httpSrv := &http.Server{
		Addr:              tpSignerListen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	fmt.Printf("IdliStack Teleport M2M Signer listening on %s (config=%s)\n", tpSignerListen, tpSignerCfg)
	return httpSrv.ListenAndServe()
}
