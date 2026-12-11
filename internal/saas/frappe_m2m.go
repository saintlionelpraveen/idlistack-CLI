package saas

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

type cachedKubeconfig struct {
	data      []byte
	expiresAt time.Time
}

type cachedVerify struct {
	user      *User
	expiresAt time.Time
}

// FrappeM2MClient authenticates SaaS control-plane actions with Frappe and
// obtains short-lived, tenant-scoped Teleport Proxy kubeconfigs strictly M2M.
type FrappeM2MClient struct {
	baseURL   string
	siteHost  string
	m2mSecret string
	httpCli   *http.Client

	cacheMu sync.Mutex
	cache   map[string]cachedKubeconfig

	verifyMu      sync.Mutex
	verifyLocks   map[string]*sync.Mutex
	verifyCache   map[string]cachedVerify
}

// NewFrappeM2MClient constructs an M2M client targeting Frappe.
func NewFrappeM2MClient(baseURL, siteHost, m2mSecret string) *FrappeM2MClient {
	if strings.TrimSpace(siteHost) == "" {
		siteHost = "fellowship"
	}
	return &FrappeM2MClient{
		baseURL:     strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		siteHost:    strings.TrimSpace(siteHost),
		m2mSecret:   strings.TrimSpace(m2mSecret),
		httpCli:     &http.Client{Timeout: 30 * time.Second},
		cache:       make(map[string]cachedKubeconfig),
		verifyLocks: make(map[string]*sync.Mutex),
		verifyCache: make(map[string]cachedVerify),
	}
}

func isTransientDeadlockErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "querydeadlockerror") || strings.Contains(low, "deadlock found")
}

func (c *FrappeM2MClient) call(ctx context.Context, method string, payload interface{}, dest interface{}) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(50*(attempt+1)) * time.Millisecond
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}
		err := c.callOnce(ctx, method, payload, dest)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isTransientDeadlockErr(err) {
			return err
		}
	}
	return lastErr
}

func (c *FrappeM2MClient) callOnce(ctx context.Context, method string, payload interface{}, dest interface{}) error {
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/method/"+method, bytes.NewReader(rawBody))
	if err != nil {
		return err
	}
	req.Host = c.siteHost
	req.Header.Set("Host", c.siteHost)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-IdliStack-M2M-Key", c.m2mSecret)

	resp, err := c.httpCli.Do(req)
	if err != nil {
		return fmt.Errorf("frappe M2M request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return fmt.Errorf("read frappe M2M response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s", parseFrappeError(body, resp.StatusCode))
	}

	var env struct {
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("invalid frappe JSON envelope: %w", err)
	}
	if dest != nil && len(env.Message) > 0 {
		if err := json.Unmarshal(env.Message, dest); err != nil {
			return fmt.Errorf("decode frappe response: %w", err)
		}
	}
	return nil
}

var (
	htmlTagRe       = regexp.MustCompile(`<[^>]+>`)
	frappeExcPrefRe = regexp.MustCompile(`^(?:[a-zA-Z_][\w.]*\.)?(?:ValidationError|DuplicateEntryError|AuthenticationError|PermissionError|DoesNotExistError):\s*`)
)

func cleanFrappeErrorText(raw string) string {
	s := htmlTagRe.ReplaceAllString(raw, " ")
	s = html.UnescapeString(s)
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	s = frappeExcPrefRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func parseFrappeError(body []byte, code int) string {
	var raw struct {
		ServerMessages string `json:"_server_messages"`
		Exception      string `json:"exception"`
		Message        string `json:"message"`
	}
	if json.Unmarshal(body, &raw) == nil {
		if raw.ServerMessages != "" {
			var outer []string
			if json.Unmarshal([]byte(raw.ServerMessages), &outer) == nil && len(outer) > 0 {
				var inner struct {
					Message string `json:"message"`
				}
				if json.Unmarshal([]byte(outer[0]), &inner) == nil && inner.Message != "" {
					if cleaned := cleanFrappeErrorText(inner.Message); cleaned != "" {
						return cleaned
					}
				}
				if cleaned := cleanFrappeErrorText(outer[0]); cleaned != "" {
					return cleaned
				}
			}
		}
		if raw.Message != "" {
			if cleaned := cleanFrappeErrorText(raw.Message); cleaned != "" {
				return cleaned
			}
		}
		if raw.Exception != "" {
			firstLine := strings.SplitN(strings.TrimSpace(raw.Exception), "\n", 2)[0]
			if cleaned := cleanFrappeErrorText(firstLine); cleaned != "" {
				return cleaned
			}
		}
	}
	return fmt.Sprintf("frappe error (%d): %s", code, strings.TrimSpace(string(body)))
}

// FrappeAuthResult holds user & session token issued by Frappe.
type FrappeAuthResult struct {
	Token      string `json:"token"`
	UserID     string `json:"userId"`
	Email      string `json:"email"`
	Role       string `json:"role"`
	MaxApps    *int   `json:"maxApps,omitempty"`
	ActiveApps *int   `json:"activeApps,omitempty"`
}

// Register creates a user in Frappe & Teleport via M2M and evicts any stale cache entries for that user ID.
func (c *FrappeM2MClient) Register(ctx context.Context, email, password, fullName string) (*FrappeAuthResult, error) {
	email = normalizeEmail(email)
	fullName = strings.TrimSpace(fullName)
	if !emailRe.MatchString(email) {
		return nil, fmt.Errorf("invalid email address")
	}
	if len(password) < 6 {
		return nil, fmt.Errorf("password must be at least 6 characters")
	}

	var res FrappeAuthResult
	if err := c.call(ctx, "idli_cli.api.auth.m2m_register", map[string]interface{}{
		"email":     email,
		"password":  password,
		"full_name": fullName,
	}, &res); err != nil {
		return nil, err
	}
	if res.Token == "" || res.UserID == "" {
		return nil, fmt.Errorf("incomplete registration response from identity server")
	}
	if res.Email == "" {
		res.Email = email
	}
	c.EvictCache(res.UserID)
	return &res, nil
}

// Login authenticates an existing Frappe user via M2M.
func (c *FrappeM2MClient) Login(ctx context.Context, email, password string) (*FrappeAuthResult, error) {
	email = normalizeEmail(email)
	var res FrappeAuthResult
	err := c.call(ctx, "idli_cli.api.auth.m2m_login", map[string]interface{}{
		"email":    email,
		"password": password,
	}, &res)
	if err == nil && res.UserID != "" {
		c.EvictVerifyCache(res.UserID)
	}
	return &res, err
}

func (c *FrappeM2MClient) tokenLock(token string) *sync.Mutex {
	c.verifyMu.Lock()
	defer c.verifyMu.Unlock()
	mu, ok := c.verifyLocks[token]
	if !ok {
		mu = &sync.Mutex{}
		c.verifyLocks[token] = mu
	}
	return mu
}

// Verify checks a session token and user enabled state in Frappe via M2M.
// Concurrent verifications for the same token are serialized with a brief RAM
// cache so MariaDB session rows do not hit concurrent lock contention.
func (c *FrappeM2MClient) Verify(ctx context.Context, token string) (*User, error) {
	mu := c.tokenLock(token)
	mu.Lock()
	defer mu.Unlock()

	now := time.Now()
	c.verifyMu.Lock()
	if cached, ok := c.verifyCache[token]; ok && now.Before(cached.expiresAt) && cached.user != nil {
		uCopy := *cached.user
		uCopy.AllowedNamespaces = append([]string(nil), cached.user.AllowedNamespaces...)
		c.verifyMu.Unlock()
		return &uCopy, nil
	}
	c.verifyMu.Unlock()

	var res struct {
		Valid             bool     `json:"valid"`
		UserID            string   `json:"userId"`
		Email             string   `json:"email"`
		Role              string   `json:"role"`
		AllowedNamespaces []string `json:"allowed_namespaces"`
		MaxApps           *int     `json:"maxApps"`
		ActiveApps        *int     `json:"activeApps"`
		IsCustomQuota     bool     `json:"isCustomQuota"`
		MaxCpuM           int      `json:"maxCpuM"`
		MaxMemMi          int      `json:"maxMemMi"`
		MaxStorageGi      int      `json:"maxStorageGi"`
		MaxReplicas       int      `json:"maxReplicas"`
	}
	if err := c.call(ctx, "idli_cli.api.auth.m2m_verify", map[string]interface{}{
		"token": token,
	}, &res); err != nil {
		return nil, err
	}
	if !res.Valid || res.UserID == "" || res.Email == "" {
		return nil, fmt.Errorf("invalid or expired Frappe session")
	}
	u := &User{
		ID:                res.UserID,
		Email:             res.Email,
		Role:              res.Role,
		IsCustomQuota:     res.IsCustomQuota,
		MaxCpuM:           res.MaxCpuM,
		MaxMemMi:          res.MaxMemMi,
		MaxStorageGi:      res.MaxStorageGi,
		MaxReplicas:       res.MaxReplicas,
		AllowedNamespaces: res.AllowedNamespaces,
	}
	if res.MaxApps != nil {
		u.MaxApps = *res.MaxApps
		u.HasMaxApps = true
	}
	if res.ActiveApps != nil {
		u.ActiveApps = *res.ActiveApps
		u.HasActiveApps = true
	}

	uCached := *u
	uCached.AllowedNamespaces = append([]string(nil), u.AllowedNamespaces...)
	c.verifyMu.Lock()
	if len(c.verifyCache) > 256 {
		for k, v := range c.verifyCache {
			if now.After(v.expiresAt) {
				delete(c.verifyCache, k)
				delete(c.verifyLocks, k)
			}
		}
	}
	c.verifyCache[token] = cachedVerify{user: &uCached, expiresAt: now.Add(2 * time.Second)}
	c.verifyMu.Unlock()

	return u, nil
}

// EvictVerifyCache removes cached session verification entries for userID while preserving kubeconfig cache.
func (c *FrappeM2MClient) EvictVerifyCache(userID string) {
	if c == nil || userID == "" {
		return
	}
	c.verifyMu.Lock()
	for k, v := range c.verifyCache {
		if v.user == nil || v.user.ID == userID {
			delete(c.verifyCache, k)
			delete(c.verifyLocks, k)
		}
	}
	c.verifyMu.Unlock()
}

// EvictCache removes any cached kubeconfig and verify state for userID.
func (c *FrappeM2MClient) EvictCache(userID string) {
	if c == nil || userID == "" {
		return
	}
	c.cacheMu.Lock()
	delete(c.cache, userID)
	c.cacheMu.Unlock()

	c.EvictVerifyCache(userID)
}

// GetTenantKubeconfig fetches (or returns cached in-RAM) short-lived Teleport Proxy
// kubeconfig strictly scoped to the tenant user's K8s identity. Never leaves the backend.
func (c *FrappeM2MClient) GetTenantKubeconfig(ctx context.Context, userID, token, appName, slug string, ensureNS bool, maxApps int) ([]byte, error) {
	if !ensureNS && userID != "" {
		c.cacheMu.Lock()
		entry, ok := c.cache[userID]
		c.cacheMu.Unlock()
		if ok && time.Until(entry.expiresAt) > 2*time.Minute && len(entry.data) > 0 {
			cp := make([]byte, len(entry.data))
			copy(cp, entry.data)
			return cp, nil
		}
	}

	var res struct {
		KubeconfigBase64 string `json:"kubeconfig"`
		Namespace        string `json:"namespace"`
		UserID           string `json:"userId"`
		ExpiresInSeconds int    `json:"expires_in_seconds"`
	}
	ensureVal := 0
	if ensureNS {
		ensureVal = 1
	}
	if err := c.call(ctx, "idli_cli.api.deploy.request_m2m_kubeconfig", map[string]interface{}{
		"token":     token,
		"app_name":  appName,
		"slug":      slug,
		"ensure_ns": ensureVal,
		"max_apps":  maxApps,
	}, &res); err != nil {
		return nil, err
	}

	kcBytes, err := base64.StdEncoding.DecodeString(res.KubeconfigBase64)
	if err != nil || len(kcBytes) == 0 {
		return nil, fmt.Errorf("invalid Teleport kubeconfig payload from Frappe")
	}

	uid := res.UserID
	if uid == "" {
		uid = userID
	}
	ttl := time.Duration(res.ExpiresInSeconds) * time.Second
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if uid != "" {
		cp := make([]byte, len(kcBytes))
		copy(cp, kcBytes)
		c.cacheMu.Lock()
		c.cache[uid] = cachedKubeconfig{data: cp, expiresAt: time.Now().Add(ttl)}
		c.cacheMu.Unlock()
	}
	return kcBytes, nil
}

// RecordDeployment persists deployment telemetry & audit history inside Frappe.
func (c *FrappeM2MClient) RecordDeployment(ctx context.Context, token string, rec *AppRecord, replicas, running int) error {
	return c.call(ctx, "idli_cli.api.deploy.m2m_record_deployment", map[string]interface{}{
		"token":            token,
		"app_name":         rec.AppName,
		"slug":             rec.Slug,
		"namespace":        rec.Namespace,
		"image_tag":        rec.Image,
		"status":           "Deployed",
		"access_url":       rec.URL,
		"replicas":         replicas,
		"running_replicas": running,
	}, nil)
}

// TeardownNamespace asks Frappe + Teleport tbot to delete a tenant namespace.
func (c *FrappeM2MClient) TeardownNamespace(ctx context.Context, token, slug, namespace string) error {
	return c.call(ctx, "idli_cli.api.deploy.m2m_teardown_namespace", map[string]interface{}{
		"token":     token,
		"slug":      slug,
		"namespace": namespace,
	}, nil)
}
