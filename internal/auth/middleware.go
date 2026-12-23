package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ctxKey struct{}

// UsernameFromContext returns the authenticated username stored by the middleware.
func UsernameFromContext(ctx context.Context) string {
	v, _ := ctx.Value(ctxKey{}).(string)
	return v
}

// Config configures the HTTP Basic Auth authenticator.
type Config struct {
	Realm           string
	UsersFilePath   string
	StaticUsers     *UsersFile
	CacheTTL        time.Duration
	MaxFailures     int
	FailureWindow   time.Duration
	ReloadInterval  time.Duration
	Logger          *slog.Logger
}

// Authenticator enforces HTTP Basic Auth with Argon2id verification, a short-TTL
// HMAC-keyed verified cache (never storing raw passwords), and per-IP failure rate limiting.
type Authenticator struct {
	realm          string
	usersFilePath  string
	cacheTTL       time.Duration
	maxFailures    int
	failureWindow  time.Duration
	reloadInterval time.Duration
	logger         *slog.Logger

	hmacKey   [32]byte
	dummyHash string
	hashSem   chan struct{}

	mu           sync.RWMutex
	users        *UsersFile
	fileModTime  time.Time
	lastReloaded time.Time
	cache        map[string]time.Time // hmac(user,pass) -> expiresAt

	failMu   sync.Mutex
	failures map[string][]time.Time // clientIP -> failure timestamps
}

// NewAuthenticator builds a new Authenticator.
func NewAuthenticator(cfg Config) (*Authenticator, error) {
	if cfg.Realm == "" {
		cfg.Realm = "OPDS Library"
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = 5 * time.Minute
	}
	if cfg.MaxFailures <= 0 {
		cfg.MaxFailures = 10
	}
	if cfg.FailureWindow <= 0 {
		cfg.FailureWindow = 5 * time.Minute
	}
	if cfg.ReloadInterval <= 0 {
		cfg.ReloadInterval = 30 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, fmt.Errorf("generate hmac key: %w", err)
	}
	dummy, err := HashPassword("dummy-timing-equalizer-password")
	if err != nil {
		return nil, err
	}

	a := &Authenticator{
		realm:          cfg.Realm,
		usersFilePath:  cfg.UsersFilePath,
		cacheTTL:       cfg.CacheTTL,
		maxFailures:    cfg.MaxFailures,
		failureWindow:  cfg.FailureWindow,
		reloadInterval: cfg.ReloadInterval,
		logger:         cfg.Logger,
		hmacKey:        key,
		dummyHash:      dummy,
		hashSem:        make(chan struct{}, 2), // cap concurrent Argon2id calls to stay within 256Mi
		cache:          make(map[string]time.Time),
		failures:       make(map[string][]time.Time),
	}

	if cfg.StaticUsers != nil {
		a.users = cfg.StaticUsers
	} else if cfg.UsersFilePath != "" {
		if err := a.reloadFromDisk(true); err != nil {
			return nil, fmt.Errorf("load users file %q: %w", cfg.UsersFilePath, err)
		}
	} else {
		a.users = NewUsersFile()
	}

	return a, nil
}

// Middleware wraps next with HTTP Basic Auth and failure rate limiting.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	challenge := fmt.Sprintf(`Basic realm=%q, charset="UTF-8"`, a.realm)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		if retryAfter := a.checkRateLimit(ip); retryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
			http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
			return
		}

		user, pass, ok := r.BasicAuth()
		if !ok || user == "" || pass == "" {
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		if !a.verify(user, pass) {
			a.recordFailure(ip)
			a.logger.Warn("authentication failed", "username", user, "client_ip", ip, "path", r.URL.Path)
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		ctx := context.WithValue(r.Context(), ctxKey{}, user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *Authenticator) verify(username, password string) bool {
	if a.usersFilePath != "" {
		_ = a.reloadFromDisk(false)
	}

	cacheKey := a.credentialKey(username, password)
	now := time.Now()

	a.mu.RLock()
	if exp, ok := a.cache[cacheKey]; ok && now.Before(exp) {
		a.mu.RUnlock()
		return true
	}
	entry, exists := a.users.Users[username]
	a.mu.RUnlock()

	targetHash := a.dummyHash
	if exists {
		targetHash = entry.Hash
	}

	a.hashSem <- struct{}{}
	ok, err := VerifyPassword(password, targetHash)
	<-a.hashSem

	if !exists || err != nil || !ok {
		return false
	}

	a.mu.Lock()
	// Periodically prune expired entries to bound memory.
	if len(a.cache) > 512 {
		for k, exp := range a.cache {
			if now.After(exp) {
				delete(a.cache, k)
			}
		}
	}
	a.cache[cacheKey] = now.Add(a.cacheTTL)
	a.mu.Unlock()
	return true
}

func (a *Authenticator) reloadFromDisk(force bool) error {
	a.mu.RLock()
	tooSoon := !force && time.Since(a.lastReloaded) < a.reloadInterval
	prevMod := a.fileModTime
	a.mu.RUnlock()
	if tooSoon {
		return nil
	}

	fi, err := os.Stat(a.usersFilePath)
	if err != nil {
		return err
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastReloaded = time.Now()
	if !force && fi.ModTime().Equal(prevMod) {
		return nil
	}
	uf, err := LoadUsersFile(a.usersFilePath)
	if err != nil {
		return err
	}
	a.users = uf
	a.fileModTime = fi.ModTime()
	// Clear verified cache whenever the user set changes so revocations take effect immediately.
	a.cache = make(map[string]time.Time)
	return nil
}

func (a *Authenticator) credentialKey(username, password string) string {
	mac := hmac.New(sha256.New, a.hmacKey[:])
	mac.Write([]byte(username))
	mac.Write([]byte{0})
	mac.Write([]byte(password))
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *Authenticator) checkRateLimit(ip string) time.Duration {
	now := time.Now()
	cutoff := now.Add(-a.failureWindow)

	a.failMu.Lock()
	defer a.failMu.Unlock()

	stamps := a.failures[ip]
	if len(stamps) == 0 {
		return 0
	}
	kept := stamps[:0]
	for _, ts := range stamps {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(a.failures, ip)
		return 0
	}
	a.failures[ip] = kept
	if len(kept) >= a.maxFailures {
		return kept[0].Add(a.failureWindow).Sub(now)
	}
	return 0
}

func (a *Authenticator) recordFailure(ip string) {
	now := time.Now()
	cutoff := now.Add(-a.failureWindow)

	a.failMu.Lock()
	defer a.failMu.Unlock()

	if len(a.failures) > 4096 {
		for k, v := range a.failures {
			if len(v) == 0 || v[len(v)-1].Before(cutoff) {
				delete(a.failures, k)
			}
		}
	}
	a.failures[ip] = append(a.failures[ip], now)
}

// clientIP extracts the client IP safely behind Google Cloud Run's load balancer.
// Cloud Run appends the actual remote peer IP as the rightmost entry of X-Forwarded-For,
// preventing clients from spoofing earlier entries.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			candidate := strings.TrimSpace(parts[i])
			if candidate != "" {
				return candidate
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}
