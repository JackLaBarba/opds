package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHashAndVerifyPasswordAndBounds(t *testing.T) {
	// M-6: Weak passwords (< 12 chars) rejected.
	if _, err := HashPassword("short"); err == nil {
		t.Fatalf("expected error for short password")
	}

	gen, err := GeneratePassword(20)
	if err != nil || len(gen) != 20 {
		t.Fatalf("GeneratePassword = (%q, %v)", gen, err)
	}

	hash, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	ok, err := VerifyPassword("correct-horse-battery-staple", hash)
	if err != nil || !ok {
		t.Fatalf("expected valid password to pass, got ok=%v err=%v", ok, err)
	}
	ok, err = VerifyPassword("wrong-password-12345", hash)
	if err != nil || ok {
		t.Fatalf("expected wrong password to fail, got ok=%v err=%v", ok, err)
	}

	// L-1: Malformed or extreme Argon2id PHC strings rejected without panicking.
	badHashes := []string{
		"$argon2id$v=19$m=32768,t=3,p=1$AAAAAAAAAAAAAAAAAAAAAA$",                 // empty hash
		"$argon2id$v=19$m=32768,t=3,p=1$short$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", // short salt
		"$argon2id$v=19$m=32768,t=99,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAA", // excessive iterations
		"$argon2id$v=19$m=9999999,t=3,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAA", // excessive memory
	}
	for _, bh := range badHashes {
		if ok, err := VerifyPassword("correct-horse-battery-staple", bh); err == nil || ok {
			t.Fatalf("expected malformed hash %q to fail, got ok=%v err=%v", bh, ok, err)
		}
	}
}

func TestMiddlewareAuthCacheRateLimitAndIPv6Bucketing(t *testing.T) {
	hash, err := HashPassword("super-secret-pass1!")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	uf := NewUsersFile()
	uf.Users["alice"] = UserEntry{Hash: hash, CreatedAt: time.Now().UTC()}

	a, err := NewAuthenticator(Config{
		StaticUsers:      uf,
		MaxFailures:      3,
		FailureWindow:    time.Minute,
		TrustedProxyHops: 1,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	handler := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello " + UsernameFromContext(r.Context())))
	}))

	// 1. Missing credentials -> 401 with WWW-Authenticate
	req := httptest.NewRequest(http.MethodGet, "/opds", nil)
	req.RemoteAddr = "203.0.113.10:1234"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("expected 401 with WWW-Authenticate, got %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	// 2. Valid credentials -> 200 (twice to exercise HMAC cache)
	for i := 0; i < 2; i++ {
		req = httptest.NewRequest(http.MethodGet, "/opds", nil)
		req.RemoteAddr = "203.0.113.10:1234"
		req.SetBasicAuth("alice", "super-secret-pass1!")
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "hello alice" {
			t.Fatalf("attempt %d: got %d %q", i, rec.Code, rec.Body.String())
		}
	}

	// 3. H-1: Rotating IPv6 addresses in the same /64 share one rate-limit bucket!
	for i := 1; i <= 3; i++ {
		req = httptest.NewRequest(http.MethodGet, "/opds", nil)
		req.Header.Add("X-Forwarded-For", "198.51.100.1") // spoofed earlier header
		req.Header.Add("X-Forwarded-For", fmt.Sprintf("2001:db8:abcd:1234::%d", i))
		req.SetBasicAuth("alice", "wrong-password-12345")
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("ipv6 bad attempt %d: expected 401, got %d", i, rec.Code)
		}
	}
	req = httptest.NewRequest(http.MethodGet, "/opds", nil)
	req.Header.Add("X-Forwarded-For", "2001:db8:abcd:1234::9999")
	req.SetBasicAuth("alice", "super-secret-pass1!")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for 4th IPv6 address in same /64, got %d", rec.Code)
	}
}

func TestRateLimiterHardCapAndProxyTrust(t *testing.T) {
	a, err := NewAuthenticator(Config{
		StaticUsers:      NewUsersFile(),
		TrustedProxyHops: 0, // local mode: must ignore X-Forwarded-For
	})
	if err != nil {
		t.Fatal(err)
	}

	// M-5: With TrustedProxyHops=0, spoofed X-Forwarded-For is ignored.
	req := httptest.NewRequest(http.MethodGet, "/opds", nil)
	req.RemoteAddr = "192.0.2.5:8080"
	req.Header.Set("X-Forwarded-For", "198.51.100.77")
	if got := a.clientRateLimitKey(req); got != "192.0.2.5" {
		t.Fatalf("expected RemoteAddr 192.0.2.5 when TrustedProxyHops=0, got %q", got)
	}

	// H-1: Map never grows beyond maxTrackedIPs under a flood of distinct IPs.
	for i := 0; i < maxTrackedIPs+200; i++ {
		a.recordFailure(fmt.Sprintf("10.%d.%d.%d", (i>>16)&0xff, (i>>8)&0xff, i&0xff))
	}
	a.failMu.Lock()
	size := len(a.failures)
	a.failMu.Unlock()
	if size > maxTrackedIPs {
		t.Fatalf("failures map size = %d, exceeds hard cap %d", size, maxTrackedIPs)
	}
}

func TestHashSemaphoreTimeoutDoesNotBlockForever(t *testing.T) {
	hash, err := HashPassword("super-secret-pass1!")
	if err != nil {
		t.Fatal(err)
	}
	uf := NewUsersFile()
	uf.Users["alice"] = UserEntry{Hash: hash, CreatedAt: time.Now().UTC()}

	a, err := NewAuthenticator(Config{
		StaticUsers: uf,
		HashTimeout: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Saturate hashSem to simulate busy Argon2id workers.
	a.hashSem <- struct{}{}
	a.hashSem <- struct{}{}
	defer func() { <-a.hashSem; <-a.hashSem }()

	handler := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/opds", nil)
	req.RemoteAddr = "203.0.113.50:1234"
	req.SetBasicAuth("alice", "super-secret-pass1!")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when hashSem saturated, got %d", rec.Code)
	}
}

func TestReloadUsersFileDetectsContentChangeEvenWithSameModTime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")

	hash, err := HashPassword("strong-password-bob!")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	uf := NewUsersFile()
	uf.Users["bob"] = UserEntry{Hash: hash, CreatedAt: time.Now().UTC()}
	data, _ := uf.MarshalJSONIndent()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write users.json: %v", err)
	}
	fixedTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(path, fixedTime, fixedTime)

	a, err := NewAuthenticator(Config{
		UsersFilePath:  path,
		ReloadInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	ok, err := a.verify(context.Background(), "127.0.0.1", "bob", "strong-password-bob!")
	if err != nil || !ok {
		t.Fatalf("expected bob to authenticate, got ok=%v err=%v", ok, err)
	}

	// H-3: Revoke bob while keeping the EXACT same ModTime (simulating Cloud Run secret volume).
	time.Sleep(10 * time.Millisecond)
	empty, _ := NewUsersFile().MarshalJSONIndent()
	if err := os.WriteFile(path, empty, 0o600); err != nil {
		t.Fatalf("overwrite users.json: %v", err)
	}
	_ = os.Chtimes(path, fixedTime, fixedTime)

	ok, err = a.verify(context.Background(), "127.0.0.1", "bob", "strong-password-bob!")
	if err != nil || ok {
		t.Fatalf("expected revoked user bob to be rejected despite identical ModTime, got ok=%v err=%v", ok, err)
	}
}

func TestCredentialKeyUnambiguous(t *testing.T) {
	a, err := NewAuthenticator(Config{StaticUsers: NewUsersFile()})
	if err != nil {
		t.Fatal(err)
	}
	// L-2: Length-prefixed key avoids boundary collisions around NUL bytes.
	k1 := a.credentialKey("a\x00b", "c")
	k2 := a.credentialKey("a", "b\x00c")
	if k1 == k2 {
		t.Fatalf("expected distinct credential keys for different username/password splits")
	}
}

func TestNonIPForwardedFallbackAndDeadlineTimeout(t *testing.T) {
	a, err := NewAuthenticator(Config{
		StaticUsers:      NewUsersFile(),
		TrustedProxyHops: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/opds", nil)
	req.RemoteAddr = "198.51.100.42:443"
	req.Header.Set("X-Forwarded-For", "not-an-ip\r\nspoof")
	if got := a.clientRateLimitKey(req); got != "198.51.100.42" {
		t.Fatalf("expected fallback to RemoteAddr 198.51.100.42, got %q", got)
	}

	// Expired request deadline while hashSem is busy must return 408 (not implicit 200).
	a.hashSem <- struct{}{}
	a.hashSem <- struct{}{}
	defer func() { <-a.hashSem; <-a.hashSem }()

	handler := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	dlReq := httptest.NewRequest(http.MethodGet, "/opds", nil).WithContext(ctx)
	dlReq.RemoteAddr = "198.51.100.43:443"
	dlReq.SetBasicAuth("alice", "super-secret-pass1!")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, dlReq)
	if rec.Code != http.StatusRequestTimeout {
		t.Fatalf("expected 408 on expired deadline, got %d", rec.Code)
	}
}

func TestGenerateDiceware(t *testing.T) {
	// Default (0) produces DefaultDicewareWords (5) hyphen-separated words from the EFF short wordlist.
	p1, err := GenerateDiceware(0)
	if err != nil {
		t.Fatalf("GenerateDiceware(0): %v", err)
	}
	if err := ValidatePassword(p1); err != nil {
		t.Fatalf("generated diceware %q failed ValidatePassword: %v", p1, err)
	}
	parts := splitHyphen(p1)
	if len(parts) != DefaultDicewareWords {
		t.Fatalf("expected %d words, got %d (%q)", DefaultDicewareWords, len(parts), p1)
	}
	wordSet := make(map[string]struct{}, 1296)
	for _, w := range loadDicewareWords() {
		wordSet[w] = struct{}{}
	}
	if len(wordSet) != 1296 {
		t.Fatalf("expected 1296 unique EFF short words, got %d", len(wordSet))
	}
	for _, w := range parts {
		if _, ok := wordSet[w]; !ok {
			t.Fatalf("word %q not in embedded EFF short wordlist", w)
		}
	}

	// Custom valid count (MinDicewareWords = 4) also passes ValidatePassword.
	p4, err := GenerateDiceware(MinDicewareWords)
	if err != nil {
		t.Fatalf("GenerateDiceware(%d): %v", MinDicewareWords, err)
	}
	if err := ValidatePassword(p4); err != nil {
		t.Fatalf("4-word diceware %q failed ValidatePassword: %v", p4, err)
	}
	if len(splitHyphen(p4)) != MinDicewareWords {
		t.Fatalf("expected %d words, got %q", MinDicewareWords, p4)
	}

	// Consecutive calls should not return the exact same passphrase.
	p2, err := GenerateDiceware(0)
	if err != nil {
		t.Fatalf("second GenerateDiceware(0): %v", err)
	}
	if p1 == p2 {
		t.Fatalf("expected distinct passphrases across calls, both were %q", p1)
	}

	// Out-of-bounds word counts return errors.
	for _, bad := range []int{-1, 1, 3, 13, 100} {
		if _, err := GenerateDiceware(bad); err == nil {
			t.Fatalf("expected error for wordCount=%d", bad)
		}
	}
}

func splitHyphen(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '-' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

