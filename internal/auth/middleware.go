package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ctxKey struct{}

const (
	maxTrackedIPs       = 4096
	maxInflightPerIP    = 2
	maxUsernameLen      = 128
	maxLogFieldLen      = 128
	hashAcquireTimeout  = 2 * time.Second
	failurePruneBackoff = 30 * time.Second
)

var errAuthBusy = errors.New("authentication worker busy")

// UsernameFromContext returns the authenticated username stored by the middleware.
func UsernameFromContext(ctx context.Context) string {
	v, _ := ctx.Value(ctxKey{}).(string)
	return v
}

// DefaultTrustedProxyHops returns 1 when running on Cloud Run (K_SERVICE set) and 0 locally.
func DefaultTrustedProxyHops() int {
	if os.Getenv("K_SERVICE") != "" {
		return 1
	}
	return 0
}

// Config configures the HTTP Basic Auth authenticator.
type Config struct {
	Realm            string
	UsersFilePath    string
	StaticUsers      *UsersFile
	CacheTTL         time.Duration
	MaxFailures      int
	FailureWindow    time.Duration
	ReloadInterval   time.Duration
	TrustedProxyHops int
	HashTimeout      time.Duration
	Logger           *slog.Logger
}

type failureRecord struct {
	stamps   []time.Time
	lastSeen time.Time
}

// Authenticator enforces HTTP Basic Auth with Argon2id verification, a short-TTL
// HMAC-keyed verified cache (never storing raw passwords), and bounded per-IP rate limiting.
type Authenticator struct {
	realm            string
	usersFilePath    string
	cacheTTL         time.Duration
	maxFailures      int
	failureWindow    time.Duration
	reloadInterval   time.Duration
	trustedProxyHops int
	hashTimeout      time.Duration
	logger           *slog.Logger

	hmacKey   [32]byte
	dummyHash string
	hashSem   chan struct{}

	reloadMu     sync.Mutex
	mu           sync.RWMutex
	users        *UsersFile
	usersGen     uint64
	fileDigest   [32]byte
	hasDigest    bool
	lastReloaded time.Time
	cache        map[string]time.Time // hmac(len(user),user,pass) -> expiresAt

	failMu    sync.Mutex
	failures  map[string]*failureRecord // normalized client IP/prefix -> failure timestamps
	inflight  map[string]int            // normalized client IP/prefix -> active uncached auths
	lastPrune time.Time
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
	if cfg.HashTimeout <= 0 {
		cfg.HashTimeout = hashAcquireTimeout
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
		realm:            cfg.Realm,
		usersFilePath:    cfg.UsersFilePath,
		cacheTTL:         cfg.CacheTTL,
		maxFailures:      cfg.MaxFailures,
		failureWindow:    cfg.FailureWindow,
		reloadInterval:   cfg.ReloadInterval,
		trustedProxyHops: cfg.TrustedProxyHops,
		hashTimeout:      cfg.HashTimeout,
		logger:           cfg.Logger,
		hmacKey:          key,
		dummyHash:        dummy,
		hashSem:          make(chan struct{}, 2), // cap concurrent Argon2id calls to stay within 256Mi
		cache:            make(map[string]time.Time),
		failures:         make(map[string]*failureRecord),
		inflight:         make(map[string]int),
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
		bucketKey := a.clientRateLimitKey(r)
		if retryAfter := a.checkRateLimit(bucketKey); retryAfter > 0 {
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
		if len(user) > maxUsernameLen || len(pass) > MaxPasswordLength || hasControlChars(user) {
			a.recordFailure(bucketKey)
			a.logger.Warn("authentication rejected: malformed credentials",
				"username", sanitizeLogField(user),
				"client_bucket", bucketKey,
				"path", sanitizeLogField(r.URL.Path))
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		verified, err := a.verify(r.Context(), bucketKey, user, pass)
		if errors.Is(err, errAuthBusy) {
			w.Header().Set("Retry-After", "2")
			http.Error(w, "Service Temporarily Unavailable", http.StatusServiceUnavailable)
			return
		}
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			http.Error(w, "Request Timeout", http.StatusRequestTimeout)
			return
		}
		if errors.Is(err, errPerIPConcurrency) {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
			return
		}
		if !verified {
			a.recordFailure(bucketKey)
			a.logger.Warn("authentication failed",
				"username", sanitizeLogField(user),
				"client_bucket", bucketKey,
				"path", sanitizeLogField(r.URL.Path))
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		ctx := context.WithValue(r.Context(), ctxKey{}, user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

var errPerIPConcurrency = errors.New("too many concurrent uncached auth attempts")

func (a *Authenticator) verify(ctx context.Context, bucketKey, username, password string) (bool, error) {
	if a.usersFilePath != "" {
		if err := a.reloadFromDisk(false); err != nil {
			a.logger.Error("failed to reload users file", "path", a.usersFilePath, "err", err)
		}
	}

	cacheKey := a.credentialKey(username, password)
	now := time.Now()

	a.mu.RLock()
	if exp, ok := a.cache[cacheKey]; ok && now.Before(exp) {
		a.mu.RUnlock()
		return true, nil
	}
	entry, exists := a.users.Users[username]
	observedGen := a.usersGen
	a.mu.RUnlock()

	if !a.acquireInflight(bucketKey) {
		return false, errPerIPConcurrency
	}
	defer a.releaseInflight(bucketKey)

	if err := a.acquireHashSem(ctx); err != nil {
		return false, err
	}
	targetHash := a.dummyHash
	if exists {
		targetHash = entry.Hash
	}
	ok, err := VerifyPassword(password, targetHash)
	<-a.hashSem

	if !exists || err != nil || !ok {
		return false, nil
	}

	a.mu.Lock()
	// Only cache if users have not been reloaded/revoked since verification started.
	if a.usersGen == observedGen {
		if len(a.cache) > 512 {
			for k, exp := range a.cache {
				if now.After(exp) {
					delete(a.cache, k)
				}
			}
			if len(a.cache) > 512 {
				a.cache = make(map[string]time.Time)
			}
		}
		a.cache[cacheKey] = now.Add(a.cacheTTL)
	}
	a.mu.Unlock()
	return true, nil
}

func (a *Authenticator) acquireHashSem(ctx context.Context) error {
	select {
	case a.hashSem <- struct{}{}:
		return nil
	default:
	}

	timer := time.NewTimer(a.hashTimeout)
	defer timer.Stop()

	select {
	case a.hashSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errAuthBusy
	}
}

func (a *Authenticator) acquireInflight(bucketKey string) bool {
	a.failMu.Lock()
	defer a.failMu.Unlock()
	if a.inflight[bucketKey] >= maxInflightPerIP {
		return false
	}
	a.inflight[bucketKey]++
	return true
}

func (a *Authenticator) releaseInflight(bucketKey string) {
	a.failMu.Lock()
	defer a.failMu.Unlock()
	if n := a.inflight[bucketKey]; n <= 1 {
		delete(a.inflight, bucketKey)
	} else {
		a.inflight[bucketKey] = n - 1
	}
}

// reloadFromDisk reads the users file and hashes its contents (rather than relying on ModTime,
// which is not guaranteed to update on Cloud Run Secret Manager volume mounts).
// reloadMu serializes disk reads so concurrent reloads cannot overwrite a newer revocation with stale data.
func (a *Authenticator) reloadFromDisk(force bool) error {
	if !force {
		a.mu.RLock()
		tooSoon := time.Since(a.lastReloaded) < a.reloadInterval
		a.mu.RUnlock()
		if tooSoon {
			return nil
		}
	}

	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()

	a.mu.RLock()
	tooSoon := !force && time.Since(a.lastReloaded) < a.reloadInterval
	prevDigest := a.fileDigest
	hasDigest := a.hasDigest
	a.mu.RUnlock()
	if tooSoon {
		return nil
	}

	data, err := os.ReadFile(a.usersFilePath)
	if err != nil {
		a.mu.Lock()
		a.lastReloaded = time.Now()
		a.mu.Unlock()
		return err
	}
	digest := sha256.Sum256(data)

	if !force && hasDigest && digest == prevDigest {
		a.mu.Lock()
		a.lastReloaded = time.Now()
		a.mu.Unlock()
		return nil
	}

	uf, err := ParseUsersJSON(data)
	if err != nil {
		a.mu.Lock()
		a.lastReloaded = time.Now()
		a.mu.Unlock()
		return err
	}

	a.mu.Lock()
	a.users = uf
	a.usersGen++
	a.fileDigest = digest
	a.hasDigest = true
	a.lastReloaded = time.Now()
	// Clear verified cache whenever the user set changes so revocations take effect immediately.
	a.cache = make(map[string]time.Time)
	a.mu.Unlock()
	return nil
}

// credentialKey computes an unambiguous length-prefixed keyed HMAC-SHA256 digest.
func (a *Authenticator) credentialKey(username, password string) string {
	mac := hmac.New(sha256.New, a.hmacKey[:])
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(username)))
	mac.Write(lenBuf[:])
	mac.Write([]byte(username))
	mac.Write([]byte(password))
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *Authenticator) checkRateLimit(bucketKey string) time.Duration {
	now := time.Now()
	cutoff := now.Add(-a.failureWindow)

	a.failMu.Lock()
	defer a.failMu.Unlock()

	rec, ok := a.failures[bucketKey]
	if !ok || len(rec.stamps) == 0 {
		return 0
	}
	kept := rec.stamps[:0]
	for _, ts := range rec.stamps {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(a.failures, bucketKey)
		return 0
	}
	rec.stamps = kept
	if len(kept) >= a.maxFailures {
		return kept[0].Add(a.failureWindow).Sub(now)
	}
	return 0
}

func (a *Authenticator) recordFailure(bucketKey string) {
	now := time.Now()
	cutoff := now.Add(-a.failureWindow)

	a.failMu.Lock()
	defer a.failMu.Unlock()

	rec, exists := a.failures[bucketKey]
	if !exists {
		if len(a.failures) >= maxTrackedIPs {
			a.evictFailuresLocked(now, cutoff)
		}
		rec = &failureRecord{}
		a.failures[bucketKey] = rec
	}
	rec.stamps = append(rec.stamps, now)
	// Bound per-IP slice length if hammered concurrently.
	if len(rec.stamps) > a.maxFailures*2 {
		rec.stamps = rec.stamps[len(rec.stamps)-a.maxFailures:]
	}
	rec.lastSeen = now
}

func (a *Authenticator) evictFailuresLocked(now, cutoff time.Time) {
	// Sweep expired entries at most once per failurePruneBackoff to prevent O(N^2) churn.
	if now.Sub(a.lastPrune) >= failurePruneBackoff {
		a.lastPrune = now
		for k, v := range a.failures {
			if len(v.stamps) == 0 || v.lastSeen.Before(cutoff) {
				delete(a.failures, k)
			}
		}
	}
	// Hard cap: if still full (e.g., distributed flood inside the 5-minute window),
	// evict the oldest entry so memory stays strictly bounded.
	if len(a.failures) >= maxTrackedIPs {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, v := range a.failures {
			if first || v.lastSeen.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.lastSeen
				first = false
			}
		}
		if oldestKey != "" {
			delete(a.failures, oldestKey)
		}
	}
}

func (a *Authenticator) clientRateLimitKey(r *http.Request) string {
	if rawIP := a.extractForwardedIP(r); rawIP != "" {
		if norm, ok := parseAndNormalizeIP(rawIP); ok {
			return norm
		}
	}
	remote := remoteAddrHost(r.RemoteAddr)
	if norm, ok := parseAndNormalizeIP(remote); ok {
		return norm
	}
	return sanitizeLogField(remote)
}

// extractForwardedIP resolves the client IP using TrustedProxyHops across all X-Forwarded-For headers.
// When TrustedProxyHops <= 0, X-Forwarded-For is ignored.
func (a *Authenticator) extractForwardedIP(r *http.Request) string {
	if a.trustedProxyHops <= 0 {
		return ""
	}
	var addrs []string
	for _, hdr := range r.Header.Values("X-Forwarded-For") {
		for _, part := range strings.Split(hdr, ",") {
			if candidate := strings.TrimSpace(part); candidate != "" {
				addrs = append(addrs, candidate)
			}
		}
	}
	if len(addrs) == 0 {
		return ""
	}
	idx := len(addrs) - a.trustedProxyHops
	if idx < 0 {
		idx = 0
	}
	return addrs[idx]
}

func remoteAddrHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(remoteAddr)
}

// parseAndNormalizeIP buckets IPv6 clients by /64 prefix to prevent /64 rotation bypasses,
// and unmaps IPv4-mapped IPv6 addresses to canonical IPv4 strings.
func parseAndNormalizeIP(raw string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String(), true
	}
	return addr.String(), true
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func sanitizeLogField(s string) string {
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxLogFieldLen {
			b.WriteString("...")
			break
		}
		if r < 0x20 || r == 0x7f {
			b.WriteByte('?')
		} else {
			b.WriteRune(r)
		}
		count++
	}
	return b.String()
}
