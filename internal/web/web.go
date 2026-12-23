package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/JackLaBarba/opds/internal/auth"
	"github.com/JackLaBarba/opds/internal/catalog"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/style.css
var styleCSS []byte

//go:embed static/favicon.svg
var faviconSVG []byte

//go:embed static/favicon.ico
var faviconICO []byte

const (
	htmlCSP         = "default-src 'none'; style-src 'self'; img-src 'self'; font-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
	defaultPageSize = 48
)

// Config configures the HTML browsing UI.
type Config struct {
	Title            string
	PageSize         int
	PublicBaseURL    string // Optional canonical base URL (e.g. https://jacks-opds.cloud.run)
	TrustedProxyHops int    // Mirrors auth.Config.TrustedProxyHops; gates X-Forwarded-Proto trust
	CatalogCache     *catalog.Cache
	Logger           *slog.Logger
}

// Handler serves the server-rendered HTML library browsing UI.
type Handler struct {
	title            string
	pageSize         int
	publicBaseURL    string
	trustedProxyHops int
	cache            *catalog.Cache
	logger           *slog.Logger

	cssETag        string
	faviconSVGETag string
	faviconICOETag string
	booksTmpl      *template.Template
	groupTmpl      *template.Template
	bookTmpl       *template.Template
}

// NewHandler compiles the embedded HTML templates and returns a ready Handler.
func NewHandler(cfg Config) (*Handler, error) {
	if cfg.Title == "" {
		cfg.Title = "OPDS Library"
	}
	if cfg.PageSize <= 0 {
		cfg.PageSize = defaultPageSize
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	funcs := template.FuncMap{
		"pathEscape": url.PathEscape,
		"slugify":    catalog.Slugify,
		"authorSlug": func(a catalog.Author) string {
			if strings.TrimSpace(a.Slug) != "" {
				return a.Slug
			}
			return catalog.Slugify(a.Name)
		},
		"joinAuthors": func(authors []catalog.Author) string {
			if len(authors) == 0 {
				return "Unknown Author"
			}
			names := make([]string, 0, len(authors))
			for _, a := range authors {
				if strings.TrimSpace(a.Name) != "" {
					names = append(names, a.Name)
				}
			}
			if len(names) == 0 {
				return "Unknown Author"
			}
			return strings.Join(names, ", ")
		},
		"formatIndex": func(v float64) string {
			return strconv.FormatFloat(v, 'f', -1, 64)
		},
		"formatBytes":     formatBytes,
		"formatPublished": formatPublished,
	}

	parsePage := func(pageFile string) (*template.Template, error) {
		return template.New("layout").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+pageFile)
	}

	booksTmpl, err := parsePage("books.html")
	if err != nil {
		return nil, fmt.Errorf("parse books template: %w", err)
	}
	groupTmpl, err := parsePage("groups.html")
	if err != nil {
		return nil, fmt.Errorf("parse groups template: %w", err)
	}
	bookTmpl, err := parsePage("book.html")
	if err != nil {
		return nil, fmt.Errorf("parse book template: %w", err)
	}

	return &Handler{
		title:            cfg.Title,
		pageSize:         cfg.PageSize,
		publicBaseURL:    strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/"),
		trustedProxyHops: cfg.TrustedProxyHops,
		cache:            cfg.CatalogCache,
		logger:           cfg.Logger,
		cssETag:          weakHashETag(styleCSS),
		faviconSVGETag:   weakHashETag(faviconSVG),
		faviconICOETag:   weakHashETag(faviconICO),
		booksTmpl:        booksTmpl,
		groupTmpl:        groupTmpl,
		bookTmpl:         bookTmpl,
	}, nil
}

func weakHashETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:12]) + `"`
}

// RegisterPublic mounts unauthenticated static icons (zero library data) onto the root mux.
func (h *Handler) RegisterPublic(mux *http.ServeMux) {
	mux.HandleFunc("GET /favicon.svg", h.serveEmbeddedAsset(faviconSVG, "image/svg+xml", "public, max-age=86400", h.faviconSVGETag))
	mux.HandleFunc("HEAD /favicon.svg", h.serveEmbeddedAsset(faviconSVG, "image/svg+xml", "public, max-age=86400", h.faviconSVGETag))
	mux.HandleFunc("GET /favicon.ico", h.serveEmbeddedAsset(faviconICO, "image/x-icon", "public, max-age=86400", h.faviconICOETag))
	mux.HandleFunc("HEAD /favicon.ico", h.serveEmbeddedAsset(faviconICO, "image/x-icon", "public, max-age=86400", h.faviconICOETag))
}

// Register mounts all HTML browsing routes onto mux (expected to be wrapped in HTTP Basic Auth).
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", h.handleHome)
	mux.HandleFunc("GET /recent", h.handleRecent)
	mux.HandleFunc("GET /authors", h.handleAuthors)
	mux.HandleFunc("GET /authors/{slug}", h.handleAuthorBooks)
	mux.HandleFunc("GET /series", h.handleSeries)
	mux.HandleFunc("GET /series/{slug}", h.handleSeriesBooks)
	mux.HandleFunc("GET /tags", h.handleTags)
	mux.HandleFunc("GET /tags/{slug}", h.handleTagBooks)
	mux.HandleFunc("GET /search", h.handleSearch)
	mux.HandleFunc("GET /books/{id}", h.handleBookDetail)
	mux.HandleFunc("GET /static/style.css", h.serveEmbeddedAsset(styleCSS, "text/css; charset=utf-8", "private, max-age=3600", h.cssETag))
	mux.HandleFunc("HEAD /static/style.css", h.serveEmbeddedAsset(styleCSS, "text/css; charset=utf-8", "private, max-age=3600", h.cssETag))
}

type basePageData struct {
	LibraryTitle string
	PageTitle    string
	ActiveNav    string
	TotalBooks   int
	HasSeries    bool
	HasTags      bool
	Query        string
	OPDSURL      string
	Username     string
}

type booksPageData struct {
	basePageData
	Heading         string
	Subtitle        string
	Books           []catalog.Book
	ShowSeriesIndex bool
	Page            int
	TotalPages      int
	PrevURL         string
	NextURL         string
}

type groupsPageData struct {
	basePageData
	Heading      string
	Subtitle     string
	ItemBasePath string
	Groups       []catalog.GroupSummary
}

type bookDetailData struct {
	basePageData
	Book catalog.Book
}

// PrefersOPDS reports whether the request explicitly asks for Atom/OPDS XML rather than HTML.
func PrefersOPDS(r *http.Request) bool {
	accept := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(accept, "text/html") {
		return false
	}
	return strings.Contains(accept, "application/atom+xml") || strings.Contains(accept, "application/xml")
}

func (h *Handler) handleHome(w http.ResponseWriter, r *http.Request) {
	if PrefersOPDS(r) {
		w.Header().Set("Cache-Control", "private, no-store")
		http.Redirect(w, r, "/opds", http.StatusFound)
		return
	}
	cat, ok := h.loadCatalog(w, r)
	if !ok {
		return
	}
	all := cat.AllSorted()
	h.renderBooksPage(w, r, cat, "all", "", "All Books",
		pluralize(len(all), "book", "books")+" sorted alphabetically", "/", nil, all, false)
}

func (h *Handler) handleRecent(w http.ResponseWriter, r *http.Request) {
	cat, ok := h.loadCatalog(w, r)
	if !ok {
		return
	}
	recent := cat.Recent()
	h.renderBooksPage(w, r, cat, "recent", "Recently Added", "Recently Added",
		"Newest additions first", "/recent", nil, recent, false)
}

func (h *Handler) handleAuthors(w http.ResponseWriter, r *http.Request) {
	cat, ok := h.loadCatalog(w, r)
	if !ok {
		return
	}
	authors := cat.Authors()
	data := groupsPageData{
		basePageData: h.baseData(r, cat, "authors", "Authors", ""),
		Heading:      "Authors",
		Subtitle:     pluralize(len(authors), "author", "authors"),
		ItemBasePath: "/authors",
		Groups:       authors,
	}
	h.render(w, r, h.groupTmpl, data)
}

func (h *Handler) handleAuthorBooks(w http.ResponseWriter, r *http.Request) {
	cat, ok := h.loadCatalog(w, r)
	if !ok {
		return
	}
	slug := r.PathValue("slug")
	name, books := cat.BooksByAuthorSlug(slug)
	if len(books) == 0 {
		http.NotFound(w, r)
		return
	}
	h.renderBooksPage(w, r, cat, "authors", name, name,
		pluralize(len(books), "book", "books"), "/authors/"+url.PathEscape(slug), nil, books, false)
}

func (h *Handler) handleSeries(w http.ResponseWriter, r *http.Request) {
	cat, ok := h.loadCatalog(w, r)
	if !ok {
		return
	}
	series := cat.SeriesList()
	data := groupsPageData{
		basePageData: h.baseData(r, cat, "series", "Series", ""),
		Heading:      "Series",
		Subtitle:     pluralize(len(series), "series", "series"),
		ItemBasePath: "/series",
		Groups:       series,
	}
	h.render(w, r, h.groupTmpl, data)
}

func (h *Handler) handleSeriesBooks(w http.ResponseWriter, r *http.Request) {
	cat, ok := h.loadCatalog(w, r)
	if !ok {
		return
	}
	slug := r.PathValue("slug")
	name, books := cat.BooksBySeriesSlug(slug)
	if len(books) == 0 {
		http.NotFound(w, r)
		return
	}
	h.renderBooksPage(w, r, cat, "series", name, name,
		pluralize(len(books), "book", "books")+" in reading order", "/series/"+url.PathEscape(slug), nil, books, true)
}

func (h *Handler) handleTags(w http.ResponseWriter, r *http.Request) {
	cat, ok := h.loadCatalog(w, r)
	if !ok {
		return
	}
	tags := cat.Tags()
	data := groupsPageData{
		basePageData: h.baseData(r, cat, "tags", "Tags", ""),
		Heading:      "Tags",
		Subtitle:     pluralize(len(tags), "tag", "tags"),
		ItemBasePath: "/tags",
		Groups:       tags,
	}
	h.render(w, r, h.groupTmpl, data)
}

func (h *Handler) handleTagBooks(w http.ResponseWriter, r *http.Request) {
	cat, ok := h.loadCatalog(w, r)
	if !ok {
		return
	}
	slug := r.PathValue("slug")
	name, books := cat.BooksByTagSlug(slug)
	if len(books) == 0 {
		http.NotFound(w, r)
		return
	}
	h.renderBooksPage(w, r, cat, "tags", name, name,
		pluralize(len(books), "book", "books"), "/tags/"+url.PathEscape(slug), nil, books, false)
}

func (h *Handler) handleSearch(w http.ResponseWriter, r *http.Request) {
	cat, ok := h.loadCatalog(w, r)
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
	heading := "Search"
	subtitle := "Enter a title, author, series, or tag"
	if q != "" {
		heading = fmt.Sprintf("Search: %s", q)
		subtitle = pluralize(len(books), "result", "results")
	}
	h.renderBooksPage(w, r, cat, "", heading, heading, subtitle, "/search", qv, books, false)
}

func (h *Handler) handleBookDetail(w http.ResponseWriter, r *http.Request) {
	cat, ok := h.loadCatalog(w, r)
	if !ok {
		return
	}
	book, _ := cat.FindByID(r.PathValue("id"))
	if book == nil {
		http.NotFound(w, r)
		return
	}
	data := bookDetailData{
		basePageData: h.baseData(r, cat, "", book.Title, ""),
		Book:         *book,
	}
	h.render(w, r, h.bookTmpl, data)
}

func (h *Handler) serveEmbeddedAsset(data []byte, contentType, cacheControl, etag string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", cacheControl)
		w.Header().Set("ETag", etag)
		if matchWeakIfNoneMatch(r.Header.Values("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	}
}

func (h *Handler) renderBooksPage(
	w http.ResponseWriter,
	r *http.Request,
	cat *catalog.Catalog,
	activeNav, pageTitle, heading, subtitle, basePath string,
	query url.Values,
	books []catalog.Book,
	showSeriesIndex bool,
) {
	page := parsePage(r)
	total := len(books)
	totalPages := (total + h.pageSize - 1) / h.pageSize
	if totalPages == 0 {
		totalPages = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * h.pageSize
	end := start + h.pageSize
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}

	pageHref := func(p int) string {
		q := make(url.Values, len(query)+1)
		for k, v := range query {
			cp := make([]string, len(v))
			copy(cp, v)
			q[k] = cp
		}
		if p > 1 {
			q.Set("page", strconv.Itoa(p))
		} else {
			q.Del("page")
		}
		if enc := q.Encode(); enc != "" {
			return basePath + "?" + enc
		}
		return basePath
	}

	var prevURL, nextURL string
	if page > 1 {
		prevURL = pageHref(page - 1)
	}
	if page < totalPages {
		nextURL = pageHref(page + 1)
	}

	qStr := ""
	if query != nil {
		qStr = query.Get("q")
	}

	data := booksPageData{
		basePageData:    h.baseData(r, cat, activeNav, pageTitle, qStr),
		Heading:         heading,
		Subtitle:        subtitle,
		Books:           books[start:end],
		ShowSeriesIndex: showSeriesIndex,
		Page:            page,
		TotalPages:      totalPages,
		PrevURL:         prevURL,
		NextURL:         nextURL,
	}
	h.render(w, r, h.booksTmpl, data)
}

func (h *Handler) baseData(r *http.Request, cat *catalog.Catalog, activeNav, pageTitle, query string) basePageData {
	return basePageData{
		LibraryTitle: h.title,
		PageTitle:    pageTitle,
		ActiveNav:    activeNav,
		TotalBooks:   len(cat.Books),
		HasSeries:    len(cat.SeriesList()) > 0,
		HasTags:      len(cat.Tags()) > 0,
		Query:        query,
		OPDSURL:      h.buildOPDSURL(r),
		Username:     auth.UsernameFromContext(r.Context()),
	}
}

func (h *Handler) loadCatalog(w http.ResponseWriter, r *http.Request) (*catalog.Catalog, bool) {
	cat, err := h.cache.Get(r.Context())
	if err != nil {
		h.logger.Error("load catalog failed", "err", err)
		http.Error(w, "Catalog temporarily unavailable", http.StatusInternalServerError)
		return nil, false
	}
	return cat, true
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, tmpl *template.Template, data any) {
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "layout", data); err != nil {
		h.logger.Error("render html template failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Security-Policy", htmlCSP)
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = buf.WriteTo(w)
	}
}

func (h *Handler) buildOPDSURL(r *http.Request) string {
	if h.publicBaseURL != "" {
		return h.publicBaseURL + "/opds"
	}
	host := strings.TrimSpace(r.Host)
	if !isSafeHost(host) {
		return "/opds"
	}
	scheme := "http"
	if r.TLS != nil || os.Getenv("K_SERVICE") != "" ||
		(h.trustedProxyHops > 0 && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		scheme = "https"
	}
	return scheme + "://" + host + "/opds"
}

// isSafeHost validates that a Host header is a plain hostname or IP with optional numeric port.
func isSafeHost(raw string) bool {
	if raw == "" || len(raw) > 255 {
		return false
	}
	host := raw
	if h, port, err := net.SplitHostPort(raw); err == nil {
		host = h
		if port == "" {
			return false
		}
		for i := 0; i < len(port); i++ {
			if port[i] < '0' || port[i] > '9' {
				return false
			}
		}
	} else {
		host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	}
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return true
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '.'
		if !ok {
			return false
		}
	}
	return !strings.HasPrefix(host, ".") && !strings.HasSuffix(host, ".")
}

func matchWeakIfNoneMatch(headerValues []string, etag string) bool {
	if len(headerValues) == 0 || etag == "" {
		return false
	}
	target := stripWeakPrefix(etag)
	for _, hdr := range headerValues {
		for _, part := range strings.Split(hdr, ",") {
			tag := strings.TrimSpace(part)
			if tag == "*" || (tag != "" && stripWeakPrefix(tag) == target) {
				return true
			}
		}
	}
	return false
}

func stripWeakPrefix(tag string) string {
	tag = strings.TrimSpace(tag)
	if strings.HasPrefix(tag, "W/") || strings.HasPrefix(tag, "w/") {
		return strings.TrimSpace(tag[2:])
	}
	return tag
}

// formatPublished truncates ISO-8601 timestamps (YYYY-MM-DD...) to YYYY-MM-DD safely.
func formatPublished(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' &&
		isASCIIDigits(s[0:4]) && isASCIIDigits(s[5:7]) && isASCIIDigits(s[8:10]) {
		return s[:10]
	}
	return s
}

func isASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

func parsePage(r *http.Request) int {
	p, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || p < 1 {
		return 1
	}
	return p
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func formatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	kb := float64(n) / 1024
	if kb < 1024 {
		return fmt.Sprintf("%.0f KB", kb)
	}
	mb := kb / 1024
	return fmt.Sprintf("%.1f MB", mb)
}
