package catalog

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
)

const CurrentVersion = 1

// Catalog is the root JSON document stored at catalog.json in GCS or local storage.
type Catalog struct {
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
	Books     []Book    `json:"books"`
}

// Book represents a single ebook entry in the catalog.
type Book struct {
	ID          string     `json:"id"`
	SHA256      string     `json:"sha256"`
	Title       string     `json:"title"`
	SortTitle   string     `json:"sort_title"`
	Authors     []Author   `json:"authors"`
	Series      string     `json:"series,omitempty"`
	SeriesIndex float64    `json:"series_index,omitempty"`
	Summary     string     `json:"summary,omitempty"`
	Tags        []string   `json:"tags,omitempty"`
	Language    string     `json:"language,omitempty"`
	Publisher   string     `json:"publisher,omitempty"`
	Published   string     `json:"published,omitempty"`
	ISBN        string     `json:"isbn,omitempty"`
	AddedAt     time.Time  `json:"added_at"`
	File        FileInfo   `json:"file"`
	Cover       *CoverInfo `json:"cover,omitempty"`
}

// Author describes a book author.
type Author struct {
	Name     string `json:"name"`
	SortName string `json:"sort_name"`
	Slug     string `json:"slug"`
}

// FileInfo points to the stored ebook binary.
type FileInfo struct {
	Object    string `json:"object"`
	Filename  string `json:"filename"`
	MimeType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
}

// CoverInfo points to the extracted cover and thumbnail objects.
type CoverInfo struct {
	FullObject  string `json:"full_object"`
	ThumbObject string `json:"thumb_object"`
	MimeType    string `json:"mime_type"`
}

// GroupSummary summarizes a navigation facet (author, series, or tag).
type GroupSummary struct {
	Name      string
	SortKey   string
	Slug      string
	Count     int
	UpdatedAt time.Time
}

// NewEmpty returns an initialized empty catalog.
func NewEmpty() *Catalog {
	return &Catalog{
		Version:   CurrentVersion,
		UpdatedAt: time.Now().UTC(),
		Books:     []Book{},
	}
}

// FindByID finds a book by its ID.
func (c *Catalog) FindByID(id string) (*Book, int) {
	for i := range c.Books {
		if c.Books[i].ID == id {
			return &c.Books[i], i
		}
	}
	return nil, -1
}

// FindBySHA256 finds an existing book with the same file hash.
func (c *Catalog) FindBySHA256(hash string) *Book {
	if hash == "" {
		return nil
	}
	for i := range c.Books {
		if strings.EqualFold(c.Books[i].SHA256, hash) {
			return &c.Books[i]
		}
	}
	return nil
}

// FindMatch finds an existing book representing the same work/edition when an EPUB's
// bytes changed (for example after editing metadata or opening in Calibre).
// It matches first by normalized ISBN (10+ digits/X), then by normalized title + authors.
func (c *Catalog) FindMatch(candidate Book) (*Book, int) {
	candISBN := normalizeISBN(candidate.ISBN)
	if candISBN != "" {
		for i := range c.Books {
			if normalizeISBN(c.Books[i].ISBN) == candISBN {
				return &c.Books[i], i
			}
		}
	}

	candTitle := Slugify(candidate.Title)
	candAuthors := normalizedAuthorSlugs(candidate.Authors)
	if candTitle == "" || len(candAuthors) == 0 {
		return nil, -1
	}
	for i := range c.Books {
		if Slugify(c.Books[i].Title) != candTitle {
			continue
		}
		if equalStringSlices(normalizedAuthorSlugs(c.Books[i].Authors), candAuthors) {
			return &c.Books[i], i
		}
	}
	return nil, -1
}

func normalizeISBN(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			b.WriteByte(c)
		} else if c == 'x' || c == 'X' {
			b.WriteByte('X')
		}
	}
	out := b.String()
	if len(out) < 10 {
		return ""
	}
	return out
}

func normalizedAuthorSlugs(authors []Author) []string {
	seen := make(map[string]struct{}, len(authors))
	var out []string
	for _, a := range authors {
		slug := firstNonEmpty(a.Slug, Slugify(a.Name))
		if slug == "" {
			continue
		}
		if _, ok := seen[slug]; ok {
			continue
		}
		seen[slug] = struct{}{}
		out = append(out, slug)
	}
	sort.Strings(out)
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// AllSorted returns all books sorted alphabetically by sort title.
func (c *Catalog) AllSorted() []Book {
	out := make([]Book, len(c.Books))
	copy(out, c.Books)
	sort.Slice(out, func(i, j int) bool {
		a := strings.ToLower(firstNonEmpty(out[i].SortTitle, out[i].Title))
		b := strings.ToLower(firstNonEmpty(out[j].SortTitle, out[j].Title))
		if a != b {
			return a < b
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Recent returns all books sorted newest-added first.
func (c *Catalog) Recent() []Book {
	out := make([]Book, len(c.Books))
	copy(out, c.Books)
	sort.Slice(out, func(i, j int) bool {
		if !out[i].AddedAt.Equal(out[j].AddedAt) {
			return out[i].AddedAt.After(out[j].AddedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// Authors returns unique authors sorted alphabetically by sort name.
func (c *Catalog) Authors() []GroupSummary {
	m := make(map[string]*GroupSummary)
	for _, b := range c.Books {
		authors := b.Authors
		if len(authors) == 0 {
			authors = []Author{{Name: "Unknown Author", SortName: "Unknown Author", Slug: "unknown-author"}}
		}
		seen := make(map[string]bool)
		for _, a := range authors {
			slug := firstNonEmpty(a.Slug, Slugify(a.Name))
			if slug == "" || seen[slug] {
				continue
			}
			seen[slug] = true
			g, ok := m[slug]
			if !ok {
				g = &GroupSummary{
					Name:      a.Name,
					SortKey:   firstNonEmpty(a.SortName, a.Name),
					Slug:      slug,
					UpdatedAt: b.AddedAt,
				}
				m[slug] = g
			}
			g.Count++
			if b.AddedAt.After(g.UpdatedAt) {
				g.UpdatedAt = b.AddedAt
			}
		}
	}
	return sortGroups(m)
}

// BooksByAuthorSlug returns all books for the given author slug, sorted by title.
func (c *Catalog) BooksByAuthorSlug(slug string) (string, []Book) {
	if strings.TrimSpace(slug) == "" {
		return "", nil
	}
	var authorName string
	var out []Book
	for _, b := range c.Books {
		authors := b.Authors
		if len(authors) == 0 {
			authors = []Author{{Name: "Unknown Author", SortName: "Unknown Author", Slug: "unknown-author"}}
		}
		for _, a := range authors {
			if firstNonEmpty(a.Slug, Slugify(a.Name)) == slug {
				if authorName == "" {
					authorName = a.Name
				}
				out = append(out, b)
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a := strings.ToLower(firstNonEmpty(out[i].SortTitle, out[i].Title))
		b := strings.ToLower(firstNonEmpty(out[j].SortTitle, out[j].Title))
		if a != b {
			return a < b
		}
		return out[i].ID < out[j].ID
	})
	return authorName, out
}

// SeriesList returns all series present in the catalog, sorted alphabetically.
func (c *Catalog) SeriesList() []GroupSummary {
	m := make(map[string]*GroupSummary)
	for _, b := range c.Books {
		name := strings.TrimSpace(b.Series)
		if name == "" {
			continue
		}
		slug := Slugify(name)
		if slug == "" {
			continue
		}
		g, ok := m[slug]
		if !ok {
			g = &GroupSummary{
				Name:      name,
				SortKey:   SortTitle(name),
				Slug:      slug,
				UpdatedAt: b.AddedAt,
			}
			m[slug] = g
		}
		g.Count++
		if b.AddedAt.After(g.UpdatedAt) {
			g.UpdatedAt = b.AddedAt
		}
	}
	return sortGroups(m)
}

// BooksBySeriesSlug returns all books in a series ordered by series index then title.
func (c *Catalog) BooksBySeriesSlug(slug string) (string, []Book) {
	if strings.TrimSpace(slug) == "" {
		return "", nil
	}
	var seriesName string
	var out []Book
	for _, b := range c.Books {
		name := strings.TrimSpace(b.Series)
		if name == "" {
			continue
		}
		if Slugify(name) == slug {
			if seriesName == "" {
				seriesName = name
			}
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SeriesIndex != out[j].SeriesIndex {
			return out[i].SeriesIndex < out[j].SeriesIndex
		}
		a := strings.ToLower(firstNonEmpty(out[i].SortTitle, out[i].Title))
		b := strings.ToLower(firstNonEmpty(out[j].SortTitle, out[j].Title))
		return a < b
	})
	return seriesName, out
}

// Tags returns all tags/subjects present in the catalog, sorted alphabetically.
func (c *Catalog) Tags() []GroupSummary {
	m := make(map[string]*GroupSummary)
	for _, b := range c.Books {
		seen := make(map[string]bool)
		for _, t := range b.Tags {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			slug := Slugify(t)
			if slug == "" || seen[slug] {
				continue
			}
			seen[slug] = true
			g, ok := m[slug]
			if !ok {
				g = &GroupSummary{
					Name:      t,
					SortKey:   t,
					Slug:      slug,
					UpdatedAt: b.AddedAt,
				}
				m[slug] = g
			}
			g.Count++
			if b.AddedAt.After(g.UpdatedAt) {
				g.UpdatedAt = b.AddedAt
			}
		}
	}
	return sortGroups(m)
}

// BooksByTagSlug returns all books matching a tag slug, sorted by title.
func (c *Catalog) BooksByTagSlug(slug string) (string, []Book) {
	if strings.TrimSpace(slug) == "" {
		return "", nil
	}
	var tagName string
	var out []Book
	for _, b := range c.Books {
		for _, t := range b.Tags {
			t = strings.TrimSpace(t)
			if t != "" && Slugify(t) == slug {
				if tagName == "" {
					tagName = t
				}
				out = append(out, b)
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a := strings.ToLower(firstNonEmpty(out[i].SortTitle, out[i].Title))
		b := strings.ToLower(firstNonEmpty(out[j].SortTitle, out[j].Title))
		return a < b
	})
	return tagName, out
}

const (
	MaxSearchQueryLen = 256
	MaxSearchTerms    = 16
)

// Search matches books where every whitespace-separated term appears in title,
// authors, series, tags, ISBN, or summary.
func (c *Catalog) Search(query string) []Book {
	q := strings.TrimSpace(query)
	if len(q) > MaxSearchQueryLen {
		q = TruncateRunes(q, MaxSearchQueryLen)
	}
	terms := strings.Fields(strings.ToLower(q))
	if len(terms) == 0 {
		return nil
	}
	if len(terms) > MaxSearchTerms {
		terms = terms[:MaxSearchTerms]
	}
	var out []Book
	for _, b := range c.Books {
		haystack := buildSearchHaystack(b)
		matched := true
		for _, term := range terms {
			if !strings.Contains(haystack, term) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a := strings.ToLower(firstNonEmpty(out[i].SortTitle, out[i].Title))
		b := strings.ToLower(firstNonEmpty(out[j].SortTitle, out[j].Title))
		if a != b {
			return a < b
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func buildSearchHaystack(b Book) string {
	var sb strings.Builder
	sb.WriteString(b.Title)
	sb.WriteByte(' ')
	sb.WriteString(b.SortTitle)
	sb.WriteByte(' ')
	sb.WriteString(b.Series)
	sb.WriteByte(' ')
	sb.WriteString(b.ISBN)
	sb.WriteByte(' ')
	sb.WriteString(b.Summary)
	for _, a := range b.Authors {
		sb.WriteByte(' ')
		sb.WriteString(a.Name)
		sb.WriteByte(' ')
		sb.WriteString(a.SortName)
	}
	for _, t := range b.Tags {
		sb.WriteByte(' ')
		sb.WriteString(t)
	}
	return strings.ToLower(sb.String())
}

func sortGroups(m map[string]*GroupSummary) []GroupSummary {
	out := make([]GroupSummary, 0, len(m))
	for _, g := range m {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		a := strings.ToLower(out[i].SortKey)
		b := strings.ToLower(out[j].SortKey)
		if a != b {
			return a < b
		}
		return out[i].Slug < out[j].Slug
	})
	return out
}

// NewID generates a 26-character Crockford Base32 ULID-compatible sortable ID.
func NewID() string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	ms := uint64(time.Now().UTC().UnixMilli())
	var raw [16]byte
	// 48-bit big-endian timestamp
	raw[0] = byte(ms >> 40)
	raw[1] = byte(ms >> 32)
	raw[2] = byte(ms >> 24)
	raw[3] = byte(ms >> 16)
	raw[4] = byte(ms >> 8)
	raw[5] = byte(ms)
	if _, err := rand.Read(raw[6:]); err != nil {
		// Fallback to pseudo-unique timestamp bits if crypto/rand ever fails
		binary.BigEndian.PutUint64(raw[8:], uint64(time.Now().UnixNano()))
	}

	var out [26]byte
	// Encode 128 bits into 26 base32 chars (top 2 bits of first char are 0)
	out[0] = alphabet[(raw[0]&0xE0)>>5]
	out[1] = alphabet[raw[0]&0x1F]
	out[2] = alphabet[(raw[1]&0xF8)>>3]
	out[3] = alphabet[((raw[1]&0x07)<<2)|((raw[2]&0xC0)>>6)]
	out[4] = alphabet[(raw[2]&0x3E)>>1]
	out[5] = alphabet[((raw[2]&0x01)<<4)|((raw[3]&0xF0)>>4)]
	out[6] = alphabet[((raw[3]&0x0F)<<1)|((raw[4]&0x80)>>7)]
	out[7] = alphabet[(raw[4]&0x7C)>>2]
	out[8] = alphabet[((raw[4]&0x03)<<3)|((raw[5]&0xE0)>>5)]
	out[9] = alphabet[raw[5]&0x1F]
	out[10] = alphabet[(raw[6]&0xF8)>>3]
	out[11] = alphabet[((raw[6]&0x07)<<2)|((raw[7]&0xC0)>>6)]
	out[12] = alphabet[(raw[7]&0x3E)>>1]
	out[13] = alphabet[((raw[7]&0x01)<<4)|((raw[8]&0xF0)>>4)]
	out[14] = alphabet[((raw[8]&0x0F)<<1)|((raw[9]&0x80)>>7)]
	out[15] = alphabet[(raw[9]&0x7C)>>2]
	out[16] = alphabet[((raw[9]&0x03)<<3)|((raw[10]&0xE0)>>5)]
	out[17] = alphabet[raw[10]&0x1F]
	out[18] = alphabet[(raw[11]&0xF8)>>3]
	out[19] = alphabet[((raw[11]&0x07)<<2)|((raw[12]&0xC0)>>6)]
	out[20] = alphabet[(raw[12]&0x3E)>>1]
	out[21] = alphabet[((raw[12]&0x01)<<4)|((raw[13]&0xF0)>>4)]
	out[22] = alphabet[((raw[13]&0x0F)<<1)|((raw[14]&0x80)>>7)]
	out[23] = alphabet[(raw[14]&0x7C)>>2]
	out[24] = alphabet[((raw[14]&0x03)<<3)|((raw[15]&0xE0)>>5)]
	out[25] = alphabet[raw[15]&0x1F]
	return string(out[:])
}

// SortTitle strips leading English articles ("The ", "A ", "An ") for alphabetical sorting.
func SortTitle(title string) string {
	t := strings.TrimSpace(title)
	lower := strings.ToLower(t)
	for _, prefix := range []string{"the ", "an ", "a "} {
		if strings.HasPrefix(lower, prefix) && len(t) > len(prefix) {
			return strings.TrimSpace(t[len(prefix):])
		}
	}
	return t
}

// DefaultAuthorSortName turns "First Last" into "Last, First" when no comma is present.
func DefaultAuthorSortName(name string) string {
	n := strings.TrimSpace(name)
	if n == "" || strings.Contains(n, ",") {
		return n
	}
	parts := strings.Fields(n)
	if len(parts) <= 1 {
		return n
	}
	last := parts[len(parts)-1]
	rest := strings.Join(parts[:len(parts)-1], " ")
	return fmt.Sprintf("%s, %s", last, rest)
}

// Slugify converts arbitrary text into a clean ASCII URL slug.
func Slugify(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		case r == '\'' || r == '’':
			// Drop apostrophes rather than splitting words
		case unicode.IsSpace(r) || r == '-' || r == '_' || r == '.' || r == ',' || r == '/' || r == '&':
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		default:
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				b.WriteRune(r)
				lastDash = false
			} else if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// TruncateRunes truncates s to at most maxRunes Unicode code points without splitting UTF-8 sequences.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// SafeFilename builds a clean download filename like "Dune - Frank Herbert.epub".
func SafeFilename(title string, authors []Author) string {
	base := sanitizeFilenamePart(title)
	if base == "" {
		base = "book"
	}
	if len(authors) > 0 && strings.TrimSpace(authors[0].Name) != "" {
		authorPart := sanitizeFilenamePart(authors[0].Name)
		if authorPart != "" {
			base = base + " - " + authorPart
		}
	}
	base = strings.TrimSpace(TruncateRunes(base, 120))
	if base == "" {
		base = "book"
	}
	return base + ".epub"
}

func sanitizeFilenamePart(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', '\r', '\n', '\t':
			b.WriteByte(' ')
		default:
			if r >= 32 {
				b.WriteRune(r)
			}
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
