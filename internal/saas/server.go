package saas

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ServerConfig holds runtime configuration for the multi-tenant SaaS server.
type ServerConfig struct {
	ListenAddr     string
	DataDir        string
	BuildkitAddr   string
	RegistryHost   string
	RegistryUser   string
	RegistryToken  string
	AppsDomain     string
	MaxAppsPerUser int
	InviteCode     string
	FrappeURL      string
	FrappeSite     string
	M2MSecret      string
}

// Server exposes the IdliStack Cloud API and Web Portal.
type Server struct {
	cfg      ServerConfig
	store    *Store
	frappe   *FrappeM2MClient
	k8s      *K8sManager
	buildSem chan struct{}
}

// NewServer creates and initializes the SaaS HTTP server.
func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.MaxAppsPerUser <= 0 {
		cfg.MaxAppsPerUser = 5
	}
	store, err := NewStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	var frappeCli *FrappeM2MClient
	if strings.TrimSpace(cfg.FrappeURL) != "" && strings.TrimSpace(cfg.M2MSecret) != "" {
		frappeCli = NewFrappeM2MClient(cfg.FrappeURL, cfg.FrappeSite, cfg.M2MSecret)
	}
	k8sMgr := NewK8sManagerWithM2M(cfg.AppsDomain, frappeCli, cfg.MaxAppsPerUser)
	k8sMgr.SetRegistryAuth(cfg.RegistryUser, cfg.RegistryToken)
	return &Server{
		cfg:      cfg,
		store:    store,
		frappe:   frappeCli,
		k8s:      k8sMgr,
		buildSem: make(chan struct{}, 2),
	}, nil
}

// Handler returns the root HTTP handler with CORS and security headers.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleUI)
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/api/v1/auth/register", s.handleRegister)
	mux.HandleFunc("/api/v1/auth/login", s.handleLogin)
	mux.HandleFunc("/api/v1/auth/me", s.requireAuth(s.handleMe))
	mux.HandleFunc("/api/v1/inspect", s.requireAuth(s.handleInspect))
	mux.HandleFunc("/api/v1/deploy", s.requireAuth(s.handleDeploy))
	mux.HandleFunc("/api/v1/apps", s.requireAuth(s.handleApps))
	mux.HandleFunc("/api/v1/apps/", s.requireAuth(s.handleAppBySlug))
	mux.HandleFunc("/api/v1/m2m/prune", s.handleM2MPrune)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-IdliStack-App, X-IdliStack-Port")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func clientIP(r *http.Request) string {
	if rip := strings.TrimSpace(r.Header.Get("X-Real-IP")); rip != "" {
		return rip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *Server) resolveMaxApps(override *int) int {
	if override != nil {
		return *override
	}
	return s.cfg.MaxAppsPerUser
}

func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if s.frappe != nil {
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, "/console?login=1", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(DashboardHTML))
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	mode := "standalone"
	if s.frappe != nil {
		mode = "frappe+teleport-m2m"
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":       true,
		"domain":   s.cfg.AppsDomain,
		"registry": s.cfg.RegistryHost,
		"authMode": mode,
	})
}

type authRequest struct {
	Email      string `json:"email"`
	Password   string `json:"password"`
	FullName   string `json:"fullName,omitempty"`
	InviteCode string `json:"inviteCode,omitempty"`
}

func bearerFromRequest(r *http.Request) string {
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authHdr) > 7 && strings.EqualFold(authHdr[:7], "bearer ") {
		return strings.TrimSpace(authHdr[7:])
	}
	return ""
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.store.AllowRate("auth:"+clientIP(r), 20, 5*time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "too many auth attempts; try again later")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var req authRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if s.cfg.InviteCode != "" && strings.TrimSpace(req.InviteCode) != s.cfg.InviteCode {
		writeErr(w, http.StatusForbidden, "valid invite code required")
		return
	}
	req.Email = normalizeEmail(req.Email)
	req.FullName = strings.TrimSpace(req.FullName)
	if !emailRe.MatchString(req.Email) {
		writeErr(w, http.StatusBadRequest, "invalid email address")
		return
	}
	if len(req.Password) < 6 {
		writeErr(w, http.StatusBadRequest, "password must be at least 6 characters")
		return
	}
	if s.frappe != nil {
		res, err := s.frappe.Register(r.Context(), req.Email, req.Password, req.FullName)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = s.store.DeleteUserAndApps(res.UserID, res.Email)
		s.frappe.EvictCache(res.UserID)
		activeApps := 0
		if res.ActiveApps != nil {
			activeApps = *res.ActiveApps
		}
		writeJSON(w, http.StatusCreated, map[string]interface{}{
			"token":      res.Token,
			"userId":     res.UserID,
			"email":      res.Email,
			"maxApps":    s.resolveMaxApps(res.MaxApps),
			"activeApps": activeApps,
		})
		return
	}
	user, err := s.store.RegisterUser(req.Email, req.Password)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	tok, err := s.store.IssueToken(user)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to issue token")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"token":      tok,
		"userId":     user.ID,
		"email":      user.Email,
		"maxApps":    s.cfg.MaxAppsPerUser,
		"activeApps": 0,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.store.AllowRate("auth:"+clientIP(r), 30, 5*time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "too many login attempts; try again later")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var req authRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	req.Email = normalizeEmail(req.Email)
	if req.Email == "" || req.Password == "" {
		writeErr(w, http.StatusBadRequest, "email and password are required")
		return
	}
	if s.frappe != nil {
		res, err := s.frappe.Login(r.Context(), req.Email, req.Password)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		activeApps := len(s.store.ListUserApps(res.UserID))
		if res.ActiveApps != nil {
			activeApps = *res.ActiveApps
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"token":      res.Token,
			"userId":     res.UserID,
			"email":      res.Email,
			"maxApps":    s.resolveMaxApps(res.MaxApps),
			"activeApps": activeApps,
		})
		return
	}
	user, err := s.store.AuthenticateUser(req.Email, req.Password)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	tok, err := s.store.IssueToken(user)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to issue token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"token":      tok,
		"userId":     user.ID,
		"email":      user.Email,
		"maxApps":    s.cfg.MaxAppsPerUser,
		"activeApps": len(s.store.ListUserApps(user.ID)),
	})
}

type authedHandler func(http.ResponseWriter, *http.Request, *User)

func (s *Server) requireAuth(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearerFromRequest(r)
		if tok == "" {
			writeErr(w, http.StatusUnauthorized, "missing Bearer token")
			return
		}
		if s.frappe != nil {
			u, err := s.frappe.Verify(r.Context(), tok)
			if err != nil {
				writeErr(w, http.StatusUnauthorized, err.Error())
				return
			}
			next(w, r, u)
			return
		}
		claims, err := s.store.VerifyToken(tok)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, err.Error())
			return
		}
		u := &User{
			ID:    claims.Sub,
			Email: claims.Email,
			Role:  claims.Role,
		}
		next(w, r, u)
	}
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	maxApps := s.cfg.MaxAppsPerUser
	if u.HasMaxApps {
		maxApps = u.MaxApps
	}
	activeApps := len(s.store.ListUserApps(u.ID))
	if u.HasActiveApps {
		activeApps = u.ActiveApps
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"userId":     u.ID,
		"email":      u.Email,
		"maxApps":    maxApps,
		"activeApps": activeApps,
	})
}

func (s *Server) handleM2MPrune(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	expected := strings.TrimSpace(s.cfg.M2MSecret)
	provided := strings.TrimSpace(r.Header.Get("X-IdliStack-M2M-Key"))
	if expected == "" || subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) != 1 {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var req struct {
		UserID     string `json:"userId"`
		Email      string `json:"email"`
		Slug       string `json:"slug"`
		Namespace  string `json:"namespace"`
		DeleteUser bool   `json:"deleteUser"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	if req.DeleteUser {
		_ = s.store.DeleteUserAndApps(req.UserID, req.Email)
		s.frappe.EvictCache(req.UserID)
	} else {
		_ = s.store.DeleteAppBySlugOrNS(req.UserID, req.Slug, req.Namespace)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
}

func (s *Server) handleInspect(w http.ResponseWriter, r *http.Request, _ *User) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("read upload: %v", err))
		return
	}
	tmpDir, err := os.MkdirTemp("", "idli-inspect-*")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer os.RemoveAll(tmpDir)

	if err := ExtractArchiveSafe(raw, tmpDir); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	portOverride, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("port")))
	plan, _, _, err := DetectAndPrepareDockerfile(r.Context(), tmpDir, portOverride)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"provider":     plan.Provider,
		"stack":        plan.Stack,
		"runtime":      plan.Runtime,
		"framework":    plan.Framework,
		"port":         plan.Port,
		"startCmd":     plan.StartCmd,
		"buildCmd":     plan.BuildCmd,
		"dependencies": plan.Dependencies,
		"resources":    plan.Resources,
		"source":       plan.DetectionSource,
		"confidence":   plan.DetectionConfidence,
	})
}

func sendSSE(w http.ResponseWriter, flusher http.Flusher, payload interface{}) {
	b, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	if flusher != nil {
		flusher.Flush()
	}
}

func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.store.AllowRate("deploy:"+u.ID, 15, 10*time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "deploy rate limit exceeded; wait a few minutes")
		return
	}

	rawName := strings.TrimSpace(r.URL.Query().Get("name"))
	if rawName == "" {
		rawName = strings.TrimSpace(r.Header.Get("X-IdliStack-App"))
	}
	if rawName == "" {
		rawName = "app"
	}
	slug := SanitizeSlug(rawName)

	// Enforce per-user quota if this is a brand-new app
	existingRec, alreadyExists := s.store.GetUserApp(u.ID, slug)
	if s.frappe != nil && u.HasMaxApps {
		targetNS := TenantNamespace(u.ID, slug)
		nsActive := false
		for _, ns := range u.AllowedNamespaces {
			if ns == targetNS {
				nsActive = true
				break
			}
		}
		if !nsActive {
			enforcedForUser := u.Role != "admin" || u.IsCustomQuota || u.MaxApps == 0
			if enforcedForUser && u.ActiveApps >= u.MaxApps {
				writeErr(w, http.StatusForbidden, fmt.Sprintf("quota reached: maximum %d apps per account (delete an old app or ask admin to raise your quota)", u.MaxApps))
				return
			}
		}
	} else if !alreadyExists {
		apps := s.store.ListUserApps(u.ID)
		if len(apps) >= s.cfg.MaxAppsPerUser {
			writeErr(w, http.StatusForbidden, fmt.Sprintf("quota reached: maximum %d apps per account (delete an old app first)", s.cfg.MaxAppsPerUser))
			return
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	rawArchive, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("failed reading workspace upload: %v", err))
		return
	}

	tmpDir, err := os.MkdirTemp("", "idli-deploy-*")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer os.RemoveAll(tmpDir)

	if err := ExtractArchiveSafe(rawArchive, tmpDir); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	// Switch response to SSE stream now that upload & validation succeeded
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	var sseMu sync.Mutex
	emitLog := func(line string) {
		sseMu.Lock()
		defer sseMu.Unlock()
		sendSSE(w, flusher, map[string]string{"type": "log", "text": line})
	}
	emitErr := func(msg string) {
		sseMu.Lock()
		defer sseMu.Unlock()
		sendSSE(w, flusher, map[string]string{"type": "error", "message": msg})
	}

	emitLog(fmt.Sprintf("Workspace extracted (%d KB). Detecting stack for %s...", len(rawArchive)/1024, slug))

	portOverride, _ := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("port")))
	if portOverride == 0 {
		portOverride, _ = strconv.Atoi(strings.TrimSpace(r.Header.Get("X-IdliStack-Port")))
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()

	plan, dfPath, _, err := DetectAndPrepareDockerfile(ctx, tmpDir, portOverride)
	if err != nil {
		emitErr(err.Error())
		return
	}
	emitLog(fmt.Sprintf("Detected stack=%s runtime=%s port=%d tier=%s cpu=%s/%s mem=%s/%s (via %s)",
		plan.Stack, plan.Runtime, plan.Port, plan.Resources.Tier,
		plan.Resources.CPURequest, plan.Resources.CPU,
		plan.Resources.MemoryRequest, plan.Resources.Memory,
		plan.DetectionSource))

	// Acquire build slot
	emitLog("Waiting for available builder slot...")
	select {
	case s.buildSem <- struct{}{}:
		defer func() { <-s.buildSem }()
	case <-ctx.Done():
		emitErr("request cancelled while waiting for builder slot")
		return
	}

	deployTag := time.Now().UTC().Format("20060102-150405")
	imageRef := BuildImageRef(s.cfg.RegistryHost, u, slug, deployTag)
	emitLog(fmt.Sprintf("Building & pushing OCI image: %s", imageRef))

	err = BuildAndPushImageWithAuth(ctx, s.cfg.BuildkitAddr, tmpDir, dfPath, imageRef, RegistryAuth{
		Username: s.cfg.RegistryUser,
		Password: s.cfg.RegistryToken,
	}, emitLog)
	if err != nil {
		emitErr(err.Error())
		return
	}
	emitLog("OCI image built & pushed cleanly. Deploying to K3s workers...")

	var savedEnv map[string]string
	if alreadyExists && existingRec != nil {
		savedEnv = existingRec.Env
	}

	tok := bearerFromRequest(r)
	rec, err := s.k8s.Deploy(ctx, DeployParams{
		User:      u,
		AuthToken: tok,
		AppName:   rawName,
		Slug:      slug,
		ImageRef:  imageRef,
		Plan:      plan,
		Env:       savedEnv,
		LogFn:     emitLog,
	})
	if err != nil {
		emitErr(err.Error())
		return
	}

	if err := s.store.UpsertApp(rec); err != nil {
		emitErr("deployed in K8s, but failed saving metadata: " + err.Error())
		return
	}
	if s.frappe != nil {
		s.frappe.EvictVerifyCache(u.ID)
	}

	sseMu.Lock()
	sendSSE(w, flusher, map[string]interface{}{
		"type": "done",
		"url":  rec.URL,
		"app":  rec,
	})
	sseMu.Unlock()
}

func (s *Server) handleApps(w http.ResponseWriter, r *http.Request, u *User) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tok := bearerFromRequest(r)
	recs := s.store.ListUserApps(u.ID)
	sort.Slice(recs, func(i, j int) bool {
		return recs[i].UpdatedAt.After(recs[j].UpdatedAt)
	})
	views := make([]*AppStatusView, 0, len(recs))
	for _, rec := range recs {
		views = append(views, s.k8s.GetLiveStatus(r.Context(), rec, false, tok))
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"apps": views})
}

func (s *Server) handleAppBySlug(w http.ResponseWriter, r *http.Request, u *User) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/apps/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeErr(w, http.StatusNotFound, "missing app name")
		return
	}
	tok := bearerFromRequest(r)
	slug := SanitizeSlug(parts[0])
	rec, ok := s.store.GetUserApp(u.ID, slug)
	if !ok {
		writeErr(w, http.StatusNotFound, fmt.Sprintf("app %q not found for your account", parts[0]))
		return
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, s.k8s.GetLiveStatus(r.Context(), rec, false, tok))
		case http.MethodDelete:
			if err := s.k8s.DeleteTenantNamespace(r.Context(), rec.Namespace, tok, slug); err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			_ = s.store.DeleteApp(u.ID, slug)
			if s.frappe != nil {
				s.frappe.EvictVerifyCache(u.ID)
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"deleted": slug, "namespace": rec.Namespace})
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}

	sub := parts[1]
	switch sub {
	case "logs":
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
		follow := r.URL.Query().Get("follow") == "1" || r.URL.Query().Get("follow") == "true"
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		flusher, _ := w.(http.Flusher)
		_ = s.k8s.StreamLogs(r.Context(), rec, tail, follow, func(line string) {
			_, _ = fmt.Fprintln(w, line)
			if flusher != nil {
				flusher.Flush()
			}
		}, tok)
	case "env":
		switch r.Method {
		case http.MethodGet:
			envMap := rec.Env
			if envMap == nil {
				envMap = map[string]string{}
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"env": envMap})
		case http.MethodPut:
			r.Body = http.MaxBytesReader(w, r.Body, 256*1024)
			var payload struct {
				Env map[string]string `json:"env"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				writeErr(w, http.StatusBadRequest, "invalid env JSON")
				return
			}
			updated, err := s.store.SetAppEnv(u.ID, slug, payload.Env)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			if err := s.k8s.UpdateEnvSecret(r.Context(), updated, payload.Env, tok); err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "env": updated.Env})
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	default:
		writeErr(w, http.StatusNotFound, "unknown endpoint")
	}
}
