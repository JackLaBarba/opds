package auth

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHashAndVerifyPassword(t *testing.T) {
	hash, err := HashPassword("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	ok, err := VerifyPassword("correct-horse-battery-staple", hash)
	if err != nil || !ok {
		t.Fatalf("expected valid password to pass, got ok=%v err=%v", ok, err)
	}
	ok, err = VerifyPassword("wrong-password", hash)
	if err != nil || ok {
		t.Fatalf("expected wrong password to fail, got ok=%v err=%v", ok, err)
	}
}

func TestMiddlewareAuthCacheAndRateLimit(t *testing.T) {
	hash, err := HashPassword("s3cret!")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	uf := NewUsersFile()
	uf.Users["alice"] = UserEntry{Hash: hash, CreatedAt: time.Now().UTC()}

	auth, err := NewAuthenticator(Config{
		StaticUsers:   uf,
		MaxFailures:   3,
		FailureWindow: time.Minute,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	handler := auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		req.SetBasicAuth("alice", "s3cret!")
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "hello alice" {
			t.Fatalf("attempt %d: got %d %q", i, rec.Code, rec.Body.String())
		}
	}

	// 3. Repeated bad passwords -> 401 x3, then 429
	for i := 0; i < 3; i++ {
		req = httptest.NewRequest(http.MethodGet, "/opds", nil)
		req.RemoteAddr = "203.0.113.99:5555"
		req.SetBasicAuth("alice", "wrong")
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad attempt %d: expected 401, got %d", i, rec.Code)
		}
	}
	req = httptest.NewRequest(http.MethodGet, "/opds", nil)
	req.RemoteAddr = "203.0.113.99:5555"
	req.SetBasicAuth("alice", "s3cret!")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after 3 failures, got %d", rec.Code)
	}
}

func TestReloadUsersFileRevokesCachedCredentials(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.json")

	hash, err := HashPassword("pw1")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	uf := NewUsersFile()
	uf.Users["bob"] = UserEntry{Hash: hash, CreatedAt: time.Now().UTC()}
	data, _ := uf.MarshalJSONIndent()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write users.json: %v", err)
	}

	a, err := NewAuthenticator(Config{
		UsersFilePath:  path,
		ReloadInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	if !a.verify("bob", "pw1") {
		t.Fatalf("expected bob to authenticate")
	}

	// Revoke bob and bump mtime so reload detects change.
	time.Sleep(10 * time.Millisecond)
	empty, _ := NewUsersFile().MarshalJSONIndent()
	if err := os.WriteFile(path, empty, 0o600); err != nil {
		t.Fatalf("overwrite users.json: %v", err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, future, future)

	if a.verify("bob", "pw1") {
		t.Fatalf("expected revoked user bob to be rejected after reload")
	}
}
