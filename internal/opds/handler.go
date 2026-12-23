package opds

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/JackLaBarba/opds/internal/auth"
	"github.com/JackLaBarba/opds/internal/catalog"
	"github.com/JackLaBarba/opds/internal/storage"
)

// RouteRegistrar mounts optional web UI routes onto the authenticated ServeMux.
type RouteRegistrar interface {
	Register(mux *http.ServeMux)
}

// ServerConfig configures the OPDS HTTP server.
type ServerConfig struct {
	Title         string
	PageSize      int
	Store         storage.Store
	CatalogCache  *catalog.Cache
	Authenticator *auth.Authenticator
	WebHandler    RouteRegistrar
	Logger        *slog.Logger
}

// Server serves OPDS 1.2 Atom XML feeds, covers, and streamed EPUB downloads.
type Server struct {
	title    string
	pageSize int
	store    storage.Store
	cache    *catalog.Cache
	auth     *auth.Authenticator
	logger   *slog.Logger
	handler  http.Handler
}

// NewServer builds the HTTP handler with security headers, public health/robots routes,
// and Basic Auth-protected OPDS (and optional HTML web catalog) routes.
func NewServer(cfg ServerConfig) *Server {
	if cfg.Title == "" {
		cfg.Title = "OPDS Library"
	}
	if cfg.PageSize <= 0 {
		cfg.PageSize = 50
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	s := &Server{
		title:    cfg.Title,
		pageSize: cfg.PageSize,
		store:    cfg.Store,
		cache:    cfg.CatalogCache,
		auth:     cfg.Authenticator,
		logger:   cfg.Logger,
	}

	protected := http.NewServeMux()
	if cfg.WebHandler != nil {
		cfg.WebHandler.Register(protected)
	} else {
		protected.HandleFunc("GET /{$}", s.handleRootRedirect)
	}
	protected.HandleFunc("GET /opds", s.handleRootFeed)
	protected.HandleFunc("GET /opds/{$}", s.handleRootFeed)
	protected.HandleFunc("GET /opds/all", s.handleAllBooks)
	protected.HandleFunc("GET /opds/recent", s.handleRecentBooks)
	protected.HandleFunc("GET /opds/authors", s.handleAuthors)
	protected.HandleFunc("GET /opds/authors/{slug}", s.handleAuthorBooks)
	protected.HandleFunc("GET /opds/series", s.handleSeries)
	protected.HandleFunc("GET /opds/series/{slug}", s.handleSeriesBooks)
	protected.HandleFunc("GET /opds/tags", s.handleTags)
	protected.HandleFunc("GET /opds/tags/{slug}", s.handleTagBooks)
	protected.HandleFunc("GET /opds/opensearch.xml", s.handleOpenSearch)
	protected.HandleFunc("GET /opds/search", s.handleSearch)
	protected.HandleFunc("GET /opds/books/{id}/download", s.handleDownload)
	protected.HandleFunc("HEAD /opds/books/{id}/download", s.handleDownload)
	protected.HandleFunc("GET /opds/books/{id}/cover", s.handleCover(false))
	protected.HandleFunc("HEAD /opds/books/{id}/cover", s.handleCover(false))
	protected.HandleFunc("GET /opds/books/{id}/thumbnail", s.handleCover(true))
	protected.HandleFunc("HEAD /opds/books/{id}/thumbnail", s.handleCover(true))

	var authedHandler http.Handler = protected
	if cfg.Authenticator != nil {
		authedHandler = cfg.Authenticator.Middleware(protected)
	}

	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", s.handleHealthz)
	root.HandleFunc("GET /robots.txt", s.handleRobots)
	if pub, ok := cfg.WebHandler.(interface{ RegisterPublic(*http.ServeMux) }); ok {
		pub.RegisterPublic(root)
	}
	root.Handle("/", authedHandler)

	s.handler = securityHeaders(root)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleRobots(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("User-agent: *\nDisallow: /\n"))
}

func (s *Server) handleRootRedirect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	http.Redirect(w, r, "/opds", http.StatusFound)
}

func (s *Server) loadCatalog(w http.ResponseWriter, r *http.Request) (*catalog.Catalog, bool) {
	cat, err := s.cache.Get(r.Context())
	if err != nil {
		s.logger.Error("load catalog failed", "err", err)
		http.Error(w, "Catalog temporarily unavailable", http.StatusInternalServerError)
		return nil, false
	}
	return cat, true
}

func (s *Server) handleRootFeed(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	writeXML(w, r, MimeNavigation, BuildRootFeed(s.title, cat))
}

func (s *Server) handleAllBooks(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	feed := BuildAcquisitionFeed("urn:opds:all", "All Books", "/opds/all", nil, cat.AllSorted(), parsePage(r), s.pageSize, cat.UpdatedAt)
	writeXML(w, r, MimeAcquisition, feed)
}

func (s *Server) handleRecentBooks(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	feed := BuildAcquisitionFeed("urn:opds:recent", "Recently Added", "/opds/recent", nil, cat.Recent(), parsePage(r), s.pageSize, cat.UpdatedAt)
	writeXML(w, r, MimeAcquisition, feed)
}

func (s *Server) handleAuthors(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	feed := BuildGroupNavFeed("urn:opds:authors", "Authors", "/opds/authors", "/opds/authors", cat.Authors(), cat.UpdatedAt)
	writeXML(w, r, MimeNavigation, feed)
}

func (s *Server) handleAuthorBooks(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	slug := r.PathValue("slug")
	name, books := cat.BooksByAuthorSlug(slug)
	if len(books) == 0 {
		http.NotFound(w, r)
		return
	}
	href := "/opds/authors/" + url.PathEscape(slug)
	feed := BuildAcquisitionFeed("urn:opds:author:"+slug, name, href, nil, books, parsePage(r), s.pageSize, cat.UpdatedAt)
	writeXML(w, r, MimeAcquisition, feed)
}

func (s *Server) handleSeries(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	feed := BuildGroupNavFeed("urn:opds:series", "Series", "/opds/series", "/opds/series", cat.SeriesList(), cat.UpdatedAt)
	writeXML(w, r, MimeNavigation, feed)
}

func (s *Server) handleSeriesBooks(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	slug := r.PathValue("slug")
	name, books := cat.BooksBySeriesSlug(slug)
	if len(books) == 0 {
		http.NotFound(w, r)
		return
	}
	href := "/opds/series/" + url.PathEscape(slug)
	feed := BuildAcquisitionFeed("urn:opds:series:"+slug, name, href, nil, books, parsePage(r), s.pageSize, cat.UpdatedAt)
	writeXML(w, r, MimeAcquisition, feed)
}

func (s *Server) handleTags(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	feed := BuildGroupNavFeed("urn:opds:tags", "Tags", "/opds/tags", "/opds/tags", cat.Tags(), cat.UpdatedAt)
	writeXML(w, r, MimeNavigation, feed)
}

func (s *Server) handleTagBooks(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	slug := r.PathValue("slug")
	name, books := cat.BooksByTagSlug(slug)
	if len(books) == 0 {
		http.NotFound(w, r)
		return
	}
	href := "/opds/tags/" + url.PathEscape(slug)
	feed := BuildAcquisitionFeed("urn:opds:tag:"+slug, name, href, nil, books, parsePage(r), s.pageSize, cat.UpdatedAt)
	writeXML(w, r, MimeAcquisition, feed)
}

func (s *Server) handleOpenSearch(w http.ResponseWriter, r *http.Request) {
	writeXML(w, r, MimeOpenSearch, BuildOpenSearch(s.title))
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(q) > catalog.MaxSearchQueryLen {
		q = catalog.TruncateRunes(q, catalog.MaxSearchQueryLen)
	}
	books := cat.Search(q)
	qv := url.Values{}
	if q != "" {
		qv.Set("q", q)
	}
	title := "Search Results"
	if q != "" {
		title = fmt.Sprintf("Search: %s", q)
	}
	feed := BuildAcquisitionFeed("urn:opds:search:"+url.QueryEscape(q), title, "/opds/search", qv, books, parsePage(r), s.pageSize, cat.UpdatedAt)
	writeXML(w, r, MimeAcquisition, feed)
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	cat, ok := s.loadCatalog(w, r)
	if !ok {
		return
	}
	book, _ := cat.FindByID(r.PathValue("id"))
	if book == nil || !strings.HasPrefix(book.File.Object, "books/") {
		http.NotFound(w, r)
		return
	}

	filename := book.File.Filename
	if filename == "" {
		filename = catalog.SafeFilename(book.Title, book.Authors)
	}
	mimeType := book.File.MimeType
	if mimeType == "" {
		mimeType = "application/epub+zip"
	}
	sentBytes := s.streamObject(w, r, book.File.Object, mimeType, "private, no-store", contentDisposition(filename))
	if r.Method == http.MethodGet && sentBytes > 0 {
		s.logger.Info("book downloaded",
			"username", auth.UsernameFromContext(r.Context()),
			"book_id", book.ID,
			"bytes", sentBytes)
	}
}

func (s *Server) handleCover(thumb bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cat, ok := s.loadCatalog(w, r)
		if !ok {
			return
		}
		book, _ := cat.FindByID(r.PathValue("id"))
		if book == nil || book.Cover == nil {
			http.NotFound(w, r)
			return
		}
		key := book.Cover.FullObject
		if thumb {
			key = book.Cover.ThumbObject
		}
		if !strings.HasPrefix(key, "covers/") {
			http.NotFound(w, r)
			return
		}
		mimeType := book.Cover.MimeType
		if mimeType == "" {
			mimeType = "image/jpeg"
		}
		s.streamObject(w, r, key, mimeType, "private, max-age=3600", "")
	}
}

func (s *Server) streamObject(w http.ResponseWriter, r *http.Request, key, fallbackMime, cacheControl, disposition string) int64 {
	// Fast single-op path for plain full GET without conditional ETag or Range headers.
	if r.Method == http.MethodGet && r.Header.Get("Range") == "" && len(r.Header.Values("If-None-Match")) == 0 {
		rc, meta, err := s.store.OpenObject(r.Context(), key, 0, -1)
		if errors.Is(err, storage.ErrNotFound) {
			w.Header().Set("Cache-Control", "private, no-store")
			http.NotFound(w, r)
			return 0
		}
		if err != nil {
			s.logger.Error("open object failed", "key", key, "err", err)
			w.Header().Set("Cache-Control", "private, no-store")
			http.Error(w, "Storage error", http.StatusInternalServerError)
			return 0
		}
		defer rc.Close()

		setObjectHeaders(w, meta, fallbackMime, cacheControl, disposition)
		w.Header().Set("Content-Length", strconv.FormatInt(meta.Size, 10))
		w.WriteHeader(http.StatusOK)
		n, _ := io.Copy(w, rc)
		return n
	}

	meta, err := s.store.ObjectMeta(r.Context(), key)
	if errors.Is(err, storage.ErrNotFound) {
		w.Header().Set("Cache-Control", "private, no-store")
		http.NotFound(w, r)
		return 0
	}
	if err != nil {
		s.logger.Error("stat object failed", "key", key, "err", err)
		w.Header().Set("Cache-Control", "private, no-store")
		http.Error(w, "Storage error", http.StatusInternalServerError)
		return 0
	}

	if meta.ETag != "" && matchIfNoneMatch(r.Header.Values("If-None-Match"), meta.ETag) {
		w.Header().Set("ETag", meta.ETag)
		if cacheControl != "" {
			w.Header().Set("Cache-Control", cacheControl)
		}
		w.WriteHeader(http.StatusNotModified)
		return 0
	}

	offset := int64(0)
	length := meta.Size
	statusCode := http.StatusOK
	contentRange := ""

	if rangeHdr := r.Header.Get("Range"); rangeHdr != "" && meta.Size > 0 {
		start, end, ok := parseSingleRange(rangeHdr, meta.Size)
		if !ok {
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", meta.Size))
			http.Error(w, "Requested Range Not Satisfiable", http.StatusRequestedRangeNotSatisfiable)
			return 0
		}
		offset = start
		length = end - start + 1
		statusCode = http.StatusPartialContent
		contentRange = fmt.Sprintf("bytes %d-%d/%d", start, end, meta.Size)
	}

	if r.Method == http.MethodHead {
		setObjectHeaders(w, meta, fallbackMime, cacheControl, disposition)
		if contentRange != "" {
			w.Header().Set("Content-Range", contentRange)
		}
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(statusCode)
		return 0
	}

	rc, _, err := s.store.OpenObject(r.Context(), key, offset, length)
	if errors.Is(err, storage.ErrNotFound) {
		w.Header().Set("Cache-Control", "private, no-store")
		http.NotFound(w, r)
		return 0
	}
	if err != nil {
		s.logger.Error("open object failed", "key", key, "err", err)
		w.Header().Set("Cache-Control", "private, no-store")
		http.Error(w, "Storage error", http.StatusInternalServerError)
		return 0
	}
	defer rc.Close()

	setObjectHeaders(w, meta, fallbackMime, cacheControl, disposition)
	if contentRange != "" {
		w.Header().Set("Content-Range", contentRange)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(statusCode)
	n, _ := io.Copy(w, rc)
	return n
}

func setObjectHeaders(w http.ResponseWriter, meta storage.ObjectMeta, fallbackMime, cacheControl, disposition string) {
	ct := fallbackMime
	if ct == "" {
		ct = meta.ContentType
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	if meta.ETag != "" {
		w.Header().Set("ETag", meta.ETag)
	}
	if !meta.Updated.IsZero() {
		w.Header().Set("Last-Modified", meta.Updated.UTC().Format(http.TimeFormat))
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	if disposition != "" {
		w.Header().Set("Content-Disposition", disposition)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Accept-Ranges", "bytes")
}

func writeXML(w http.ResponseWriter, r *http.Request, contentType string, v any) {
	body, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		http.Error(w, "XML serialization error", http.StatusInternalServerError)
		return
	}
	payload := make([]byte, 0, len(xml.Header)+len(body)+1)
	payload = append(payload, xml.Header...)
	payload = append(payload, body...)
	payload = append(payload, '\n')

	w.Header().Set("Content-Type", contentType+"; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(payload)
	}
}

func parsePage(r *http.Request) int {
	p, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || p < 1 {
		return 1
	}
	return p
}

// parseSingleRange parses an RFC 7233 single byte range (bytes=start-end, bytes=start-, bytes=-suffix).
func parseSingleRange(header string, size int64) (start, end int64, ok bool) {
	if !strings.HasPrefix(header, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(strings.TrimPrefix(header, "bytes="))
	if strings.Contains(spec, ",") {
		return 0, 0, false
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	sPart, ePart := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if sPart == "" {
		// Suffix byte range: bytes=-N
		n, err := strconv.ParseInt(ePart, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	}
	s, err := strconv.ParseInt(sPart, 10, 64)
	if err != nil || s < 0 || s >= size {
		return 0, 0, false
	}
	if ePart == "" {
		return s, size - 1, true
	}
	e, err := strconv.ParseInt(ePart, 10, 64)
	if err != nil || e < s {
		return 0, 0, false
	}
	if e >= size {
		e = size - 1
	}
	return s, e, true
}

// matchIfNoneMatch performs RFC 9110 §13.1.2 weak ETag comparison across all If-None-Match headers.
func matchIfNoneMatch(headerValues []string, etag string) bool {
	if len(headerValues) == 0 || etag == "" {
		return false
	}
	target := stripWeakETagPrefix(etag)
	for _, hdr := range headerValues {
		for _, part := range strings.Split(hdr, ",") {
			tag := strings.TrimSpace(part)
			if tag == "*" || (tag != "" && stripWeakETagPrefix(tag) == target) {
				return true
			}
		}
	}
	return false
}

func stripWeakETagPrefix(tag string) string {
	tag = strings.TrimSpace(tag)
	if strings.HasPrefix(tag, "W/") || strings.HasPrefix(tag, "w/") {
		return strings.TrimSpace(tag[2:])
	}
	return tag
}

// contentDisposition builds an RFC 6266 / RFC 5987 compliant attachment header.
func contentDisposition(filename string) string {
	ascii := make([]byte, 0, len(filename))
	for i := 0; i < len(filename); i++ {
		c := filename[i]
		if c >= 32 && c < 127 && c != '"' && c != '\\' && c != ';' {
			ascii = append(ascii, c)
		} else {
			ascii = append(ascii, '_')
		}
	}
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, string(ascii), encodeRFC5987(filename))
}

func encodeRFC5987(s string) string {
	const hexChars = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAttrChar := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '!' || c == '#' || c == '$' || c == '&' || c == '+' || c == '-' || c == '.' ||
			c == '^' || c == '_' || c == '`' || c == '|' || c == '~'
		if isAttrChar {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexChars[c>>4])
			b.WriteByte(hexChars[c&0x0F])
		}
	}
	return b.String()
}
