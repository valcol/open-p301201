package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/pbkdf2"

	"open-p301201/internal/csprng"
)

const (
	pbkdf2Iterations = 60000
	sessionCookie    = "p301_session"
	sessionTTL       = 7 * 24 * time.Hour
	maxSessions      = 16
	maxLoginFails    = 5
	loginLockoutDur  = 60 * time.Second
)

// HashPassword derives a salted PBKDF2-HMAC-SHA256 password hash string.
func HashPassword(password string) (string, error) {
	if len(password) < 8 || len(password) > 128 {
		return "", errors.New("password must be 8 to 128 characters")
	}
	salt := make([]byte, 16)
	if err := csprng.Read(salt); err != nil {
		return "", err
	}
	dk := pbkdf2.Key([]byte(password), salt, pbkdf2Iterations, 32, sha256.New)
	return fmt.Sprintf("pbkdf2$%d$%s$%s", pbkdf2Iterations, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

// VerifyPassword verifies a plaintext password against a stored PBKDF2 hash in constant time.
func VerifyPassword(password, encoded string) bool {
	parts := strings.Split(strings.TrimSpace(encoded), "$")
	if len(parts) != 4 || parts[0] != "pbkdf2" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 10000 || iter > 500000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) < 8 {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil || len(want) != 32 {
		return false
	}
	got := pbkdf2.Key([]byte(password), salt, iter, 32, sha256.New)
	return subtle.ConstantTimeCompare(got, want) == 1
}

type sessionEntry struct {
	expires time.Time
}

type failEntry struct {
	count       int
	lockedUntil time.Time
	lastSeen    time.Time
}

// AuthManager manages the Web UI admin password, HttpOnly sessions, Basic Auth, and per-IP login rate limiting.
type AuthManager struct {
	mu       sync.Mutex
	hash     string
	sessions map[string]sessionEntry
	fails    map[string]failEntry
	onSave   func(newHash string) error
	onSetup  func()
}

// NewAuthManager initializes an AuthManager with an optional existing PBKDF2 hash and persistence callback.
func NewAuthManager(initialHash string, onSave func(newHash string) error, onSetup func()) *AuthManager {
	return &AuthManager{
		hash:     strings.TrimSpace(initialHash),
		sessions: make(map[string]sessionEntry),
		fails:    make(map[string]failEntry),
		onSave:   onSave,
		onSetup:  onSetup,
	}
}

func (a *AuthManager) Configured() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hash != ""
}

// ClearPassword removes the stored Web password and revokes all active sessions (used for physical PA6 reset).
func (a *AuthManager) ClearPassword() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.onSave != nil {
		if err := a.onSave(""); err != nil {
			return err
		}
	}
	a.hash = ""
	a.sessions = make(map[string]sessionEntry)
	a.fails = make(map[string]failEntry)
	return nil
}

// SetupInitialPassword sets the admin password once when none is configured yet, returning a fresh session token.
func (a *AuthManager) SetupInitialPassword(password string) (string, error) {
	a.mu.Lock()
	if a.hash != "" {
		a.mu.Unlock()
		return "", errors.New("admin password is already configured")
	}
	a.mu.Unlock()

	h, err := HashPassword(password)
	if err != nil {
		return "", err
	}

	a.mu.Lock()
	if a.hash != "" {
		a.mu.Unlock()
		return "", errors.New("admin password is already configured")
	}
	if a.onSave != nil {
		if err := a.onSave(h); err != nil {
			a.mu.Unlock()
			return "", err
		}
	}
	a.hash = h
	tok := a.createSessionLocked()
	cb := a.onSetup
	a.mu.Unlock()

	if cb != nil {
		cb()
	}
	return tok, nil
}

// ChangePassword updates the admin password after verifying the current one and revokes all other sessions.
func (a *AuthManager) ChangePassword(currentPass, newPass string) (string, error) {
	a.mu.Lock()
	curHash := a.hash
	a.mu.Unlock()
	if curHash == "" {
		return "", errors.New("admin password is not configured")
	}
	if !VerifyPassword(currentPass, curHash) {
		return "", errors.New("current password is incorrect")
	}
	newHash, err := HashPassword(newPass)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.onSave != nil {
		if err := a.onSave(newHash); err != nil {
			return "", err
		}
	}
	a.hash = newHash
	a.sessions = make(map[string]sessionEntry)
	return a.createSessionLocked(), nil
}

// Login checks rate limiting and verifies password, returning (sessionToken, lockedOut, ok).
func (a *AuthManager) Login(clientIP, password string) (string, bool, bool) {
	now := time.Now()
	a.mu.Lock()
	hash := a.hash
	if hash == "" {
		a.mu.Unlock()
		return "", false, false
	}
	fe := a.fails[clientIP]
	if now.Before(fe.lockedUntil) {
		a.mu.Unlock()
		return "", true, false
	}
	a.mu.Unlock()

	if VerifyPassword(password, hash) {
		a.mu.Lock()
		delete(a.fails, clientIP)
		tok := a.createSessionLocked()
		a.mu.Unlock()
		return tok, false, true
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	// Prune stale fail entries if table grows
	if len(a.fails) > 64 {
		for k, v := range a.fails {
			if now.Sub(v.lastSeen) > 5*time.Minute {
				delete(a.fails, k)
			}
		}
	}
	fe = a.fails[clientIP]
	fe.count++
	fe.lastSeen = now
	if fe.count >= maxLoginFails {
		fe.lockedUntil = now.Add(loginLockoutDur)
		fe.count = 0
	}
	a.fails[clientIP] = fe
	return "", now.Before(fe.lockedUntil), false
}

// Logout removes a single session token.
func (a *AuthManager) Logout(token string) {
	if token == "" {
		return
	}
	a.mu.Lock()
	delete(a.sessions, token)
	a.mu.Unlock()
}

// AuthenticateRequest validates either a session cookie or HTTP Basic Auth (admin:<password>).
func (a *AuthManager) AuthenticateRequest(clientIP, cookieHdr, authHdr string) bool {
	tok := extractCookie(cookieHdr, sessionCookie)
	if tok != "" && a.validateSession(tok) {
		return true
	}
	if strings.HasPrefix(authHdr, "Basic ") || strings.HasPrefix(authHdr, "basic ") {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(authHdr[6:]))
		if err != nil {
			return false
		}
		parts := strings.SplitN(string(raw), ":", 2)
		if len(parts) != 2 {
			return false
		}
		if parts[0] != "" && !strings.EqualFold(parts[0], "admin") {
			return false
		}
		now := time.Now()
		a.mu.Lock()
		hash := a.hash
		fe := a.fails[clientIP]
		if hash == "" || now.Before(fe.lockedUntil) {
			a.mu.Unlock()
			return false
		}
		a.mu.Unlock()
		if VerifyPassword(parts[1], hash) {
			return true
		}
		a.mu.Lock()
		fe = a.fails[clientIP]
		fe.count++
		fe.lastSeen = now
		if fe.count >= maxLoginFails {
			fe.lockedUntil = now.Add(loginLockoutDur)
			fe.count = 0
		}
		a.fails[clientIP] = fe
		a.mu.Unlock()
	}
	return false
}

func (a *AuthManager) validateSession(tok string) bool {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hash == "" {
		return false
	}
	ent, ok := a.sessions[tok]
	if !ok {
		return false
	}
	if now.After(ent.expires) {
		delete(a.sessions, tok)
		return false
	}
	// Sliding expiration
	a.sessions[tok] = sessionEntry{expires: now.Add(sessionTTL)}
	return true
}

func (a *AuthManager) createSessionLocked() string {
	now := time.Now()
	for k, v := range a.sessions {
		if now.After(v.expires) {
			delete(a.sessions, k)
		}
	}
	for len(a.sessions) >= maxSessions {
		var oldestK string
		var oldestT time.Time
		for k, v := range a.sessions {
			if oldestK == "" || v.expires.Before(oldestT) {
				oldestK = k
				oldestT = v.expires
			}
		}
		delete(a.sessions, oldestK)
	}
	b := make([]byte, 32)
	_ = csprng.Read(b)
	tok := hex.EncodeToString(b)
	a.sessions[tok] = sessionEntry{expires: now.Add(sessionTTL)}
	return tok
}

func extractCookie(cookieHdr, name string) string {
	if cookieHdr == "" {
		return ""
	}
	for _, part := range strings.Split(cookieHdr, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 && kv[0] == name {
			return strings.TrimSpace(kv[1])
		}
	}
	return ""
}
