package opds

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/JackLaBarba/opds/internal/admin"
	"github.com/JackLaBarba/opds/internal/auth"
	"github.com/JackLaBarba/opds/internal/catalog"
	"github.com/JackLaBarba/opds/internal/storage"
)

func createFixtureEPUB(t *testing.T, dir, fileName, title, author, series, tag string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name string, b []byte) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(b)
	}

	img := image.NewRGBA(image.Rect(0, 0, 200, 300))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var imgBuf bytes.Buffer
	_ = png.Encode(&imgBuf, img)

	add("mimetype", []byte("application/epub+zip"))
	add("META-INF/container.xml", []byte(`<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`))
	opf := `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="3.0"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>` + title + `</dc:title><dc:creator>` + author + `</dc:creator><dc:subject>` + tag + `</dc:subject><meta property="belongs-to-collection" id="c1">` + series + `</meta><meta refines="#c1" property="group-position">1</meta></metadata><manifest><item id="cov" href="cover.png" media-type="image/png" properties="cover-image"/></manifest></package>`
	add("content.opf", []byte(opf))
	add("cover.png", imgBuf.Bytes())
	_ = zw.Close()

	p := filepath.Join(dir, fileName)
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOPDSServerEndToEnd(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fixtureDir := t.TempDir()
	epubPath := createFixtureEPUB(t, fixtureDir, "dune.epub", "Dune", "Frank Herbert", "Dune Chronicles", "Sci-Fi")
	book, _, err := admin.AddBook(ctx, store, epubPath, admin.AddOptions{})
	if err != nil {
		t.Fatalf("AddBook: %v", err)
	}

	hash, err := auth.HashPassword("friend-strong-pass!")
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
	srv := NewServer(ServerConfig{
		Title:         "Test Library",
		Store:         store,
		CatalogCache:  cache,
		Authenticator: authenticator,
	})

	// 1. /healthz and /robots.txt are accessible unauthenticated.
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "ok" {
		t.Fatalf("GET /healthz = %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("missing security headers: %+v", rec.Header())
	}

	// 2. /opds and / require Basic Auth.
	for _, path := range []string{"/", "/opds", "/opds/all", "/opds/books/" + book.ID + "/download"} {
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s = %d, want 401", path, rec.Code)
		}
	}

	authedGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.SetBasicAuth("alice", "friend-strong-pass!")
		r := httptest.NewRecorder()
		srv.ServeHTTP(r, req)
		return r
	}

	// 3. Authenticated / redirects to /opds with private, no-store.
	rec = authedGet("/")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/opds" || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("GET / = %d loc=%q cc=%q", rec.Code, rec.Header().Get("Location"), rec.Header().Get("Cache-Control"))
	}

	// 4. Root navigation feed parses as valid Atom XML with expected subsections.
	rec = authedGet("/opds")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "kind=navigation") {
		t.Fatalf("GET /opds = %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var rootFeed Feed
	if err := xml.Unmarshal(rec.Body.Bytes(), &rootFeed); err != nil {
		t.Fatalf("unmarshal /opds XML: %v", err)
	}
	if len(rootFeed.Entries) < 5 {
		t.Fatalf("expected 5 navigation entries (all, recent, authors, series, tags), got %d", len(rootFeed.Entries))
	}

	// 5. All books, author, series, tag, search, and OpenSearch feeds all work.
	for _, p := range []string{
		"/opds/all",
		"/opds/recent",
		"/opds/authors/frank-herbert",
		"/opds/series/dune-chronicles",
		"/opds/tags/sci-fi",
		"/opds/search?q=herbert",
	} {
		rec = authedGet(p)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", p, rec.Code)
		}
		var acq Feed
		if err := xml.Unmarshal(rec.Body.Bytes(), &acq); err != nil {
			t.Fatalf("unmarshal %s: %v", p, err)
		}
		if len(acq.Entries) != 1 || acq.Entries[0].Title != "Dune" {
			t.Fatalf("GET %s entries = %+v", p, acq.Entries)
		}
	}

	rec = authedGet("/opds/opensearch.xml")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "{searchTerms}") {
		t.Fatalf("GET /opds/opensearch.xml = %d", rec.Code)
	}

	// 6. Cover & thumbnail endpoints return JPEG bytes and honor ETag/304.
	for _, p := range []string{"/opds/books/" + book.ID + "/cover", "/opds/books/" + book.ID + "/thumbnail"} {
		rec = authedGet(p)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" || rec.Body.Len() == 0 {
			t.Fatalf("GET %s = %d ct=%q len=%d", p, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
		etag := rec.Header().Get("ETag")
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.SetBasicAuth("alice", "friend-strong-pass!")
		req.Header.Set("If-None-Match", etag)
		rec304 := httptest.NewRecorder()
		srv.ServeHTTP(rec304, req)
		if rec304.Code != http.StatusNotModified {
			t.Fatalf("GET %s with matching ETag = %d, want 304", p, rec304.Code)
		}
	}

	// 7. EPUB download supports full download and byte-range streaming.
	rec = authedGet("/opds/books/" + book.ID + "/download")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/epub+zip" {
		t.Fatalf("download = %d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	fullBytes := rec.Body.Bytes()

	rangeReq := httptest.NewRequest(http.MethodGet, "/opds/books/"+book.ID+"/download", nil)
	rangeReq.SetBasicAuth("alice", "friend-strong-pass!")
	rangeReq.Header.Set("Range", "bytes=0-15")
	rangeRec := httptest.NewRecorder()
	srv.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent || !bytes.Equal(rangeRec.Body.Bytes(), fullBytes[:16]) {
		t.Fatalf("range download = %d len=%d", rangeRec.Code, rangeRec.Body.Len())
	}

	// 8. RFC 5987 strict escaping check on Content-Disposition.
	cd := contentDisposition("O'Reilly (2026); test.epub")
	if strings.Contains(cd, "UTF-8''O'Reilly") || strings.Contains(cd, "(") && strings.Contains(strings.Split(cd, "UTF-8''")[1], "(") {
		t.Fatalf("expected RFC 5987 encoding of non-attr chars, got %q", cd)
	}

	// 9. Weak ETag (W/"...") from Cloud Run GFE still matches for 304.
	covRec := authedGet("/opds/books/" + book.ID + "/cover")
	weakReq := httptest.NewRequest(http.MethodGet, "/opds/books/"+book.ID+"/cover", nil)
	weakReq.SetBasicAuth("alice", "friend-strong-pass!")
	weakReq.Header.Set("If-None-Match", "W/"+covRec.Header().Get("ETag"))
	weakRec := httptest.NewRecorder()
	srv.ServeHTTP(weakRec, weakReq)
	if weakRec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 on weak ETag, got %d", weakRec.Code)
	}

	// 10. HEAD /opds sets Content-Length and sends empty body.
	headReq := httptest.NewRequest(http.MethodHead, "/opds", nil)
	headReq.SetBasicAuth("alice", "friend-strong-pass!")
	headRec := httptest.NewRecorder()
	srv.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK || headRec.Header().Get("Content-Length") == "" || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD /opds = %d cl=%q body=%d", headRec.Code, headRec.Header().Get("Content-Length"), headRec.Body.Len())
	}

	// 11. Missing underlying EPUB or cover must NOT leak Content-Disposition or max-age=3600 on 404.
	_ = store.DeleteObject(ctx, book.File.Object)
	_ = store.DeleteObject(ctx, book.Cover.FullObject)
	missDL := authedGet("/opds/books/" + book.ID + "/download")
	if missDL.Code != http.StatusNotFound || missDL.Header().Get("Content-Disposition") != "" {
		t.Fatalf("missing EPUB 404 leaked headers: code=%d cd=%q", missDL.Code, missDL.Header().Get("Content-Disposition"))
	}
	missCov := authedGet("/opds/books/" + book.ID + "/cover")
	if missCov.Code != http.StatusNotFound || strings.Contains(missCov.Header().Get("Cache-Control"), "max-age") {
		t.Fatalf("missing cover 404 leaked cache header: code=%d cc=%q", missCov.Code, missCov.Header().Get("Cache-Control"))
	}
}
