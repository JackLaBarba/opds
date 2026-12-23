package web_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/JackLaBarba/opds/internal/auth"
	"github.com/JackLaBarba/opds/internal/catalog"
	"github.com/JackLaBarba/opds/internal/opds"
	"github.com/JackLaBarba/opds/internal/storage"
	"github.com/JackLaBarba/opds/internal/web"
)

func setupTestServer(t *testing.T) (*opds.Server, *catalog.Book) {
	t.Helper()
	ctx := context.Background()
	store, err := storage.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	book := catalog.Book{
		ID:          "01TESTBOOK0000000000000001",
		Title:       `Dune <script>alert("xss")</script>`,
		SortTitle:   "Dune",
		Authors:     []catalog.Author{{Name: "Frank Herbert", SortName: "Herbert, Frank", Slug: "frank-herbert"}},
		Series:      "Dune Chronicles",
		SeriesIndex: 1,
		Summary:     `Arrakis <b>desert</b> planet`,
		Tags:        []string{"Sci-Fi", "Classic"},
		Language:    "en",
		Publisher:   "Chilton",
		Published:   "1965-08-01",
		ISBN:        "9780441172719",
		AddedAt:     time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC),
		File: catalog.FileInfo{
			Object:    "books/01TESTBOOK0000000000000001/dune.epub",
			Filename:  "Dune - Frank Herbert.epub",
			MimeType:  "application/epub+zip",
			SizeBytes: 2_500_000,
		},
		Cover: &catalog.CoverInfo{
			FullObject:  "covers/01TESTBOOK0000000000000001/cover.jpg",
			ThumbObject: "covers/01TESTBOOK0000000000000001/thumb.jpg",
			MimeType:    "image/jpeg",
		},
	}

	cat := catalog.NewEmpty()
	cat.Books = append(cat.Books, book)
	if _, err := store.WriteCatalog(ctx, cat, 0); err != nil {
		t.Fatal(err)
	}

	hash, err := auth.HashPassword("strong-web-password!")
	if err != nil {
		t.Fatal(err)
	}
	uf := auth.NewUsersFile()
	uf.Users["alice"] = auth.UserEntry{Hash: hash, CreatedAt: time.Now().UTC()}
	authenticator, err := auth.NewAuthenticator(auth.Config{StaticUsers: uf})
	if err != nil {
		t.Fatal(err)
	}

	cache := catalog.NewCache(store, storage.ErrNotFound, time.Second)
	webHandler, err := web.NewHandler(web.Config{
		Title:            "Jack's Library",
		TrustedProxyHops: 1,
		CatalogCache:     cache,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv := opds.NewServer(opds.ServerConfig{
		Title:         "Jack's Library",
		Store:         store,
		CatalogCache:  cache,
		Authenticator: authenticator,
		WebHandler:    webHandler,
	})
	return srv, &book
}

func TestWebUIAuthCSPContentNegotiationAndXSS(t *testing.T) {
	srv, book := setupTestServer(t)

	// 1. All HTML & static routes require Basic Auth.
	for _, p := range []string{"/", "/recent", "/authors", "/series", "/tags", "/search?q=dune", "/books/" + book.ID, "/static/style.css"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", p, rec.Code)
		}
	}

	// 2. OPDS client requesting Accept: application/atom+xml at / still redirects to /opds.
	opdsReq := httptest.NewRequest(http.MethodGet, "/", nil)
	opdsReq.Header.Set("Accept", "application/atom+xml")
	opdsReq.SetBasicAuth("alice", "strong-web-password!")
	opdsRec := httptest.NewRecorder()
	srv.ServeHTTP(opdsRec, opdsReq)
	if opdsRec.Code != http.StatusFound || opdsRec.Header().Get("Location") != "/opds" {
		t.Fatalf("OPDS Accept at / = %d loc=%q, want 302 -> /opds", opdsRec.Code, opdsRec.Header().Get("Location"))
	}

	authedGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "jacks-opds.cloud.run"
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		req.Header.Set("X-Forwarded-Proto", "https")
		req.SetBasicAuth("alice", "strong-web-password!")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 3. Home page renders escaped HTML, strict zero-script CSP, private Cache-Control, and OPDS URL.
	rec := authedGet("/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "style-src 'self'") || strings.Contains(csp, "script-src") {
		t.Fatalf("unexpected CSP: %q", csp)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<script>alert") {
		t.Fatalf("XSS payload was not HTML-escaped in response")
	}
	if !strings.Contains(body, "https://jacks-opds.cloud.run/opds") {
		t.Fatalf("expected OPDS URL in footer disclosure")
	}

	// 4. All browsing pages & book detail render 200 OK with expected links.
	for _, p := range []string{
		"/recent",
		"/authors",
		"/authors/frank-herbert",
		"/series",
		"/series/dune-chronicles",
		"/tags",
		"/tags/sci-fi",
		"/search?q=herbert",
		"/books/" + book.ID,
	} {
		r := authedGet(p)
		if r.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", p, r.Code)
		}
		if strings.Contains(r.Body.String(), "<script>alert") {
			t.Fatalf("unescaped XSS on %s", p)
		}
	}

	detail := authedGet("/books/" + book.ID).Body.String()
	if !strings.Contains(detail, "/opds/books/"+book.ID+"/download") || !strings.Contains(detail, "/opds/books/"+book.ID+"/cover") {
		t.Fatalf("book detail missing download or cover link")
	}

	// 5. CSS endpoint serves embedded stylesheet and honors both strong and weak ETag/304.
	cssRec := authedGet("/static/style.css")
	if cssRec.Code != http.StatusOK || !strings.HasPrefix(cssRec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("GET /static/style.css = %d ct=%q", cssRec.Code, cssRec.Header().Get("Content-Type"))
	}
	etag := cssRec.Header().Get("ETag")
	for _, inm := range []string{etag, "W/" + etag, `"other", W/` + etag} {
		req304 := httptest.NewRequest(http.MethodGet, "/static/style.css", nil)
		req304.SetBasicAuth("alice", "strong-web-password!")
		req304.Header.Set("If-None-Match", inm)
		rec304 := httptest.NewRecorder()
		srv.ServeHTTP(rec304, req304)
		if rec304.Code != http.StatusNotModified {
			t.Fatalf("expected 304 for If-None-Match %q, got %d", inm, rec304.Code)
		}
	}

	// 6. Malformed Host header falls back to safe relative "/opds".
	badHostReq := httptest.NewRequest(http.MethodGet, "/", nil)
	badHostReq.Host = "evil.com/phish?x=1"
	badHostReq.SetBasicAuth("alice", "strong-web-password!")
	badHostRec := httptest.NewRecorder()
	srv.ServeHTTP(badHostRec, badHostReq)
	if strings.Contains(badHostRec.Body.String(), "evil.com") {
		t.Fatalf("malformed Host header leaked into rendered OPDS URL")
	}

	// 7. HEAD / sets Content-Length and sends empty body.
	headReq := httptest.NewRequest(http.MethodHead, "/", nil)
	headReq.SetBasicAuth("alice", "strong-web-password!")
	headRec := httptest.NewRecorder()
	srv.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK || headRec.Header().Get("Content-Length") == "" || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD / = %d cl=%q body=%d", headRec.Code, headRec.Header().Get("Content-Length"), headRec.Body.Len())
	}

	// 8. Unknown book ID returns 404.
	if r := authedGet("/books/does-not-exist"); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown book, got %d", r.Code)
	}

	// 9. Rendered HTML links to both SVG and ICO favicons.
	if !strings.Contains(body, `href="/favicon.svg"`) || !strings.Contains(body, `href="/favicon.ico"`) {
		t.Fatalf("expected favicon link tags in HTML layout")
	}
}

func TestFaviconPublicRoutes(t *testing.T) {
	srv, _ := setupTestServer(t)

	for _, tc := range []struct {
		path string
		ct   string
	}{
		{"/favicon.svg", "image/svg+xml"},
		{"/favicon.ico", "image/x-icon"},
	} {
		// Favicons are intentionally unauthenticated so browsers don't generate 401 noise.
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("unauthenticated GET %s = %d, want 200", tc.path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != tc.ct {
			t.Fatalf("GET %s Content-Type = %q, want %q", tc.path, ct, tc.ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=86400" {
			t.Fatalf("GET %s Cache-Control = %q", tc.path, cc)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("GET %s returned empty body", tc.path)
		}

		// Conditional GET with weak ETag returns 304 Not Modified.
		etag := rec.Header().Get("ETag")
		if etag == "" {
			t.Fatalf("GET %s missing ETag", tc.path)
		}
		req304 := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req304.Header.Set("If-None-Match", "W/"+etag)
		rec304 := httptest.NewRecorder()
		srv.ServeHTTP(rec304, req304)
		if rec304.Code != http.StatusNotModified {
			t.Fatalf("conditional GET %s = %d, want 304", tc.path, rec304.Code)
		}

		// HEAD returns Content-Length with empty body.
		recHead := httptest.NewRecorder()
		srv.ServeHTTP(recHead, httptest.NewRequest(http.MethodHead, tc.path, nil))
		if recHead.Code != http.StatusOK || recHead.Header().Get("Content-Length") == "" || recHead.Body.Len() != 0 {
			t.Fatalf("HEAD %s = %d cl=%q body=%d", tc.path, recHead.Code, recHead.Header().Get("Content-Length"), recHead.Body.Len())
		}
	}
}

