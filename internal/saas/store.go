package saas

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// User represents a registered SaaS tenant account.
type User struct {
	ID                string    `json:"id"`
	Email             string    `json:"email"`
	SaltHex           string    `json:"saltHex"`
	PasswordHash      string    `json:"passwordHash"`
	Role              string    `json:"role"`
	CreatedAt         time.Time `json:"createdAt"`
	MaxApps           int       `json:"-"`
	HasMaxApps        bool      `json:"-"`
	ActiveApps        int       `json:"-"`
	HasActiveApps     bool      `json:"-"`
	IsCustomQuota     bool      `json:"-"`
	MaxCpuM           int       `json:"-"`
	MaxMemMi          int       `json:"-"`
	MaxStorageGi      int       `json:"-"`
	MaxReplicas       int       `json:"-"`
	AllowedNamespaces []string  `json:"-"`
}

// AppRecord stores metadata and env vars for a tenant deployment.
type AppRecord struct {
	OwnerID      string            `json:"ownerId"`
	OwnerEmail   string            `json:"ownerEmail"`
	AppName      string            `json:"appName"`
	Slug         string            `json:"slug"`
	Namespace    string            `json:"namespace"`
	Host         string            `json:"host"`
	URL          string            `json:"url"`
	Image        string            `json:"image"`
	Port         int               `json:"port"`
	Stack        string            `json:"stack"`
	Framework    string            `json:"framework,omitempty"`
	Dependencies []string          `json:"dependencies,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	CreatedAt    time.Time         `json:"createdAt"`
	UpdatedAt    time.Time         `json:"updatedAt"`
}

type persistedState struct {
	Users map[string]*User      `json:"users"`
	Apps  map[string]*AppRecord `json:"apps"`
}

// TokenClaims holds the signed bearer token claims.
type TokenClaims struct {
	Sub   string `json:"sub"`
	Email string `json:"email"`
	Role  string `json:"role"`
	Exp   int64  `json:"exp"`
}

// Store provides concurrency-safe persistent storage and auth tokens.
type Store struct {
	mu       sync.RWMutex
	dataDir  string
	hmacKey  []byte
	state    persistedState
	rlMu     sync.Mutex
	rateHits map[string]*rateBucket
}

type rateBucket struct {
	count int
	reset time.Time
}

// NewStore initializes or loads persistent SaaS state and HMAC signing key.
func NewStore(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	keyPath := filepath.Join(dataDir, "hmac.key")
	key, err := os.ReadFile(keyPath)
	if err != nil || len(key) < 32 {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("generate hmac key: %w", err)
		}
		if err := os.WriteFile(keyPath, key, 0600); err != nil {
			return nil, fmt.Errorf("persist hmac key: %w", err)
		}
	}

	s := &Store{
		dataDir:  dataDir,
		hmacKey:  key,
		rateHits: make(map[string]*rateBucket),
		state: persistedState{
			Users: make(map[string]*User),
			Apps:  make(map[string]*AppRecord),
		},
	}

	statePath := filepath.Join(dataDir, "state.json")
	if raw, err := os.ReadFile(statePath); err == nil && len(raw) > 0 {
		var loaded persistedState
		if err := json.Unmarshal(raw, &loaded); err == nil {
			if loaded.Users != nil {
				s.state.Users = loaded.Users
			}
			if loaded.Apps != nil {
				s.state.Apps = loaded.Apps
			}
		}
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(&s.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dataDir, "state.json.tmp")
	final := filepath.Join(s.dataDir, "state.json")
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

var emailRe = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// pbkdf2HMACSHA256 stretches password+salt cleanly with stdlib HMAC-SHA256.
func stretchPassword(password string, salt []byte) string {
	const iterations = 50000
	mac := hmac.New(sha256.New, []byte(password))
	mac.Write(salt)
	mac.Write([]byte{0, 0, 0, 1})
	u := mac.Sum(nil)
	out := make([]byte, len(u))
	copy(out, u)
	for i := 1; i < iterations; i++ {
		m := hmac.New(sha256.New, []byte(password))
		m.Write(u)
		u = m.Sum(nil)
		for j := range out {
			out[j] ^= u[j]
		}
	}
	return hex.EncodeToString(out)
}

// RegisterUser creates a new tenant account if the email is valid and unused.
func (s *Store) RegisterUser(email, password string) (*User, error) {
	email = normalizeEmail(email)
	if !emailRe.MatchString(email) {
		return nil, fmt.Errorf("invalid email address")
	}
	if len(password) < 6 {
		return nil, fmt.Errorf("password must be at least 6 characters")
	}

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	idBytes := make([]byte, 4)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.state.Users[email]; exists {
		return nil, fmt.Errorf("an account with this email already exists")
	}

	user := &User{
		ID:           "u" + hex.EncodeToString(idBytes),
		Email:        email,
		SaltHex:      hex.EncodeToString(salt),
		PasswordHash: stretchPassword(password, salt),
		Role:         "user",
		CreatedAt:    time.Now().UTC(),
	}
	s.state.Users[email] = user
	if err := s.saveLocked(); err != nil {
		delete(s.state.Users, email)
		return nil, err
	}
	return user, nil
}

// AuthenticateUser verifies email + password using constant-time comparison.
func (s *Store) AuthenticateUser(email, password string) (*User, error) {
	email = normalizeEmail(email)
	s.mu.RLock()
	user, exists := s.state.Users[email]
	s.mu.RUnlock()
	if !exists {
		return nil, fmt.Errorf("invalid email or password")
	}
	salt, err := hex.DecodeString(user.SaltHex)
	if err != nil {
		return nil, fmt.Errorf("corrupt user record")
	}
	expected := stretchPassword(password, salt)
	if subtle.ConstantTimeCompare([]byte(expected), []byte(user.PasswordHash)) != 1 {
		return nil, fmt.Errorf("invalid email or password")
	}
	return user, nil
}

// IssueToken signs a 30-day HMAC-SHA256 bearer token for the given user.
func (s *Store) IssueToken(user *User) (string, error) {
	claims := TokenClaims{
		Sub:   user.ID,
		Email: user.Email,
		Role:  user.Role,
		Exp:   time.Now().Add(30 * 24 * time.Hour).Unix(),
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payload)
	m := hmac.New(sha256.New, s.hmacKey)
	m.Write([]byte(payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	return payloadB64 + "." + sigB64, nil
}

// VerifyToken validates token signature and expiration and returns claims.
func (s *Store) VerifyToken(token string) (*TokenClaims, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 2 {
		return nil, fmt.Errorf("malformed auth token")
	}
	m := hmac.New(sha256.New, s.hmacKey)
	m.Write([]byte(parts[0]))
	expectedSig := base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(expectedSig), []byte(parts[1])) != 1 {
		return nil, fmt.Errorf("invalid auth token signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("invalid auth token encoding")
	}
	var claims TokenClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, fmt.Errorf("invalid auth token payload")
	}
	if time.Now().Unix() > claims.Exp {
		return nil, fmt.Errorf("auth token expired; please sign in again")
	}
	if claims.Sub == "" || claims.Email == "" {
		return nil, fmt.Errorf("incomplete auth token claims")
	}
	return &claims, nil
}

func appKey(userID, slug string) string {
	return userID + "/" + slug
}

// ListUserApps returns copies of all apps owned by userID.
func (s *Store) ListUserApps(userID string) []*AppRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var res []*AppRecord
	for _, app := range s.state.Apps {
		if app.OwnerID == userID {
			cp := *app
			if app.Env != nil {
				cp.Env = make(map[string]string, len(app.Env))
				for k, v := range app.Env {
					cp.Env[k] = v
				}
			}
			res = append(res, &cp)
		}
	}
	return res
}

// GetUserApp returns a single app owned by userID if present.
func (s *Store) GetUserApp(userID, slug string) (*AppRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	app, ok := s.state.Apps[appKey(userID, slug)]
	if !ok {
		return nil, false
	}
	cp := *app
	if app.Env != nil {
		cp.Env = make(map[string]string, len(app.Env))
		for k, v := range app.Env {
			cp.Env[k] = v
		}
	}
	return &cp, true
}

// UpsertApp stores or updates an app record atomically.
func (s *Store) UpsertApp(rec *AppRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := appKey(rec.OwnerID, rec.Slug)
	if prev, ok := s.state.Apps[k]; ok {
		rec.CreatedAt = prev.CreatedAt
		if rec.Env == nil && prev.Env != nil {
			rec.Env = prev.Env
		}
	} else {
		rec.CreatedAt = time.Now().UTC()
	}
	rec.UpdatedAt = time.Now().UTC()
	s.state.Apps[k] = rec
	return s.saveLocked()
}

// SetAppEnv merges or replaces environment variables for a user's app.
func (s *Store) SetAppEnv(userID, slug string, env map[string]string) (*AppRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := appKey(userID, slug)
	rec, ok := s.state.Apps[k]
	if !ok {
		return nil, fmt.Errorf("app %q not found", slug)
	}
	cp := make(map[string]string, len(env))
	for ek, ev := range env {
		cp[ek] = ev
	}
	rec.Env = cp
	rec.UpdatedAt = time.Now().UTC()
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	out := *rec
	return &out, nil
}

// DeleteApp removes an app record from persistent storage.
func (s *Store) DeleteApp(userID, slug string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.state.Apps, appKey(userID, slug))
	return s.saveLocked()
}

// DeleteAppBySlugOrNS removes an app matching userID+slug or namespace.
func (s *Store) DeleteAppBySlugOrNS(userID, slug, ns string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if userID != "" && slug != "" {
		delete(s.state.Apps, appKey(userID, slug))
	}
	if ns != "" {
		for k, app := range s.state.Apps {
			if app.Namespace == ns && (userID == "" || app.OwnerID == userID) {
				delete(s.state.Apps, k)
			}
		}
	}
	return s.saveLocked()
}

// DeleteUserAndApps purges a user record and all of their app records from state.json.
func (s *Store) DeleteUserAndApps(userID, email string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	normEmail := normalizeEmail(email)
	if normEmail != "" {
		delete(s.state.Users, normEmail)
	}
	for k, u := range s.state.Users {
		if (userID != "" && u.ID == userID) || (normEmail != "" && normalizeEmail(u.Email) == normEmail) {
			delete(s.state.Users, k)
		}
	}
	for k, app := range s.state.Apps {
		if (userID != "" && app.OwnerID == userID) || (normEmail != "" && normalizeEmail(app.OwnerEmail) == normEmail) {
			delete(s.state.Apps, k)
		}
	}
	return s.saveLocked()
}

// AllowRate applies a simple per-key fixed-window rate limit.
func (s *Store) AllowRate(key string, limit int, window time.Duration) bool {
	now := time.Now()
	s.rlMu.Lock()
	defer s.rlMu.Unlock()
	b, ok := s.rateHits[key]
	if !ok || now.After(b.reset) {
		s.rateHits[key] = &rateBucket{count: 1, reset: now.Add(window)}
		return true
	}
	if b.count >= limit {
		return false
	}
	b.count++
	return true
}
