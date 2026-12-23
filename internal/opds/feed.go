package opds

import (
	"encoding/xml"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/JackLaBarba/opds/internal/catalog"
)

const (
	AtomNS       = "http://www.w3.org/2005/Atom"
	DublinCoreNS = "http://purl.org/dc/terms/"
	OPDSNS       = "http://opds-spec.org/2010/catalog"
	ThreadNS     = "http://purl.org/syndication/thread/1.0"

	MimeNavigation  = "application/atom+xml;profile=opds-catalog;kind=navigation"
	MimeAcquisition = "application/atom+xml;profile=opds-catalog;kind=acquisition"
	MimeOpenSearch  = "application/opensearchdescription+xml"

	RelAcquisition = "http://opds-spec.org/acquisition"
	RelImage       = "http://opds-spec.org/image"
	RelThumbnail   = "http://opds-spec.org/image/thumbnail"
)

// Feed represents an OPDS 1.2 Atom XML feed.
type Feed struct {
	XMLName xml.Name `xml:"feed"`
	Xmlns   string   `xml:"xmlns,attr"`
	DC      string   `xml:"xmlns:dc,attr"`
	OPDS    string   `xml:"xmlns:opds,attr"`
	Thr     string   `xml:"xmlns:thr,attr"`
	ID      string   `xml:"id"`
	Title   string   `xml:"title"`
	Updated string   `xml:"updated"`
	Author  *Author  `xml:"author,omitempty"`
	Links   []Link   `xml:"link"`
	Entries []Entry  `xml:"entry"`
}

// Author represents an Atom <author> element.
type Author struct {
	Name string `xml:"name"`
}

// Link represents an Atom <link> element.
type Link struct {
	Rel    string `xml:"rel,attr"`
	Href   string `xml:"href,attr"`
	Type   string `xml:"type,attr,omitempty"`
	Title  string `xml:"title,attr,omitempty"`
	Length int64  `xml:"length,attr,omitempty"`
	Count  int    `xml:"thr:count,attr,omitempty"`
}

// Entry represents an Atom <entry> element (navigation or acquisition).
type Entry struct {
	ID         string     `xml:"id"`
	Title      string     `xml:"title"`
	Updated    string     `xml:"updated"`
	Authors    []Author   `xml:"author,omitempty"`
	Language   string     `xml:"dc:language,omitempty"`
	Publisher  string     `xml:"dc:publisher,omitempty"`
	Issued     string     `xml:"dc:issued,omitempty"`
	Identifier string     `xml:"dc:identifier,omitempty"`
	Categories []Category `xml:"category,omitempty"`
	Summary    *Text      `xml:"summary,omitempty"`
	Content    *Text      `xml:"content,omitempty"`
	Links      []Link     `xml:"link"`
}

// Category represents an Atom <category> tag.
type Category struct {
	Term  string `xml:"term,attr"`
	Label string `xml:"label,attr"`
}

// Text represents an Atom text construct with type attribute.
type Text struct {
	Type string `xml:"type,attr"`
	Body string `xml:",chardata"`
}

// OpenSearchDescription represents /opds/opensearch.xml.
type OpenSearchDescription struct {
	XMLName     xml.Name        `xml:"OpenSearchDescription"`
	Xmlns       string          `xml:"xmlns,attr"`
	ShortName   string          `xml:"ShortName"`
	Description string          `xml:"Description"`
	InputEnc    string          `xml:"InputEncoding"`
	OutputEnc   string          `xml:"OutputEncoding"`
	URLs        []OpenSearchURL `xml:"Url"`
}

// OpenSearchURL describes the search endpoint template.
type OpenSearchURL struct {
	Type     string `xml:"type,attr"`
	Template string `xml:"template,attr"`
}

func baseFeed(id, title, selfHref, selfType string, updated time.Time) *Feed {
	if updated.IsZero() {
		updated = time.Now().UTC()
	}
	return &Feed{
		Xmlns:   AtomNS,
		DC:      DublinCoreNS,
		OPDS:    OPDSNS,
		Thr:     ThreadNS,
		ID:      id,
		Title:   title,
		Updated: updated.UTC().Format(time.RFC3339),
		Author:  &Author{Name: title},
		Links: []Link{
			{Rel: "self", Href: selfHref, Type: selfType},
			{Rel: "start", Href: "/opds", Type: MimeNavigation},
			{Rel: "search", Href: "/opds/opensearch.xml", Type: MimeOpenSearch, Title: "Search"},
		},
	}
}

// BuildRootFeed builds the top-level OPDS navigation catalog.
func BuildRootFeed(libraryTitle string, cat *catalog.Catalog) *Feed {
	f := baseFeed("urn:opds:root", libraryTitle, "/opds", MimeNavigation, cat.UpdatedAt)
	updated := formatTime(cat.UpdatedAt)

	addNav := func(id, title, href, mime, subtitle string, count int) {
		f.Entries = append(f.Entries, Entry{
			ID:      id,
			Title:   title,
			Updated: updated,
			Content: &Text{Type: "text", Body: subtitle},
			Links: []Link{
				{Rel: "subsection", Href: href, Type: mime, Count: count},
			},
		})
	}

	addNav("urn:opds:all", "All Books", "/opds/all", MimeAcquisition,
		pluralize(len(cat.Books), "book", "books")+" sorted alphabetically", len(cat.Books))
	addNav("urn:opds:recent", "Recently Added", "/opds/recent", MimeAcquisition,
		"Newest additions first", len(cat.Books))
	authors := cat.Authors()
	addNav("urn:opds:authors", "By Author", "/opds/authors", MimeNavigation,
		pluralize(len(authors), "author", "authors"), len(authors))

	series := cat.SeriesList()
	if len(series) > 0 {
		addNav("urn:opds:series", "By Series", "/opds/series", MimeNavigation,
			pluralize(len(series), "series", "series"), len(series))
	}
	tags := cat.Tags()
	if len(tags) > 0 {
		addNav("urn:opds:tags", "By Tag", "/opds/tags", MimeNavigation,
			pluralize(len(tags), "tag", "tags"), len(tags))
	}
	return f
}

// BuildGroupNavFeed builds a navigation feed for authors, series, or tags.
func BuildGroupNavFeed(id, title, selfHref, itemBaseHref string, groups []catalog.GroupSummary, updated time.Time) *Feed {
	f := baseFeed(id, title, selfHref, MimeNavigation, updated)
	for _, g := range groups {
		href := itemBaseHref + "/" + url.PathEscape(g.Slug)
		f.Entries = append(f.Entries, Entry{
			ID:      id + ":" + g.Slug,
			Title:   g.Name,
			Updated: formatTime(g.UpdatedAt),
			Content: &Text{Type: "text", Body: pluralize(g.Count, "book", "books")},
			Links: []Link{
				{Rel: "subsection", Href: href, Type: MimeAcquisition, Count: g.Count},
			},
		})
	}
	return f
}

// BuildAcquisitionFeed builds a paginated OPDS 1.2 acquisition feed for books.
func BuildAcquisitionFeed(id, title, baseHref string, query url.Values, books []catalog.Book, page, pageSize int, updated time.Time) *Feed {
	if pageSize <= 0 {
		pageSize = 50
	}
	total := len(books)
	totalPages := (total + pageSize - 1) / pageSize
	if totalPages == 0 {
		totalPages = 1
	}
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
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
		if encoded := q.Encode(); encoded != "" {
			return baseHref + "?" + encoded
		}
		return baseHref
	}

	f := baseFeed(id, title, pageHref(page), MimeAcquisition, updated)
	if totalPages > 1 {
		f.Links = append(f.Links, Link{Rel: "first", Href: pageHref(1), Type: MimeAcquisition})
		if page > 1 {
			f.Links = append(f.Links, Link{Rel: "previous", Href: pageHref(page - 1), Type: MimeAcquisition})
		}
		if page < totalPages {
			f.Links = append(f.Links, Link{Rel: "next", Href: pageHref(page + 1), Type: MimeAcquisition})
		}
		f.Links = append(f.Links, Link{Rel: "last", Href: pageHref(totalPages), Type: MimeAcquisition})
	}

	start := (page - 1) * pageSize
	end := start + pageSize
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}

	for _, b := range books[start:end] {
		f.Entries = append(f.Entries, bookToEntry(b))
	}
	return f
}

func bookToEntry(b catalog.Book) Entry {
	entry := Entry{
		ID:        "urn:opds:book:" + b.ID,
		Title:     b.Title,
		Updated:   formatTime(b.AddedAt),
		Language:  b.Language,
		Publisher: b.Publisher,
		Issued:    b.Published,
	}
	if b.ISBN != "" {
		entry.Identifier = "urn:isbn:" + b.ISBN
	}
	for _, a := range b.Authors {
		entry.Authors = append(entry.Authors, Author{Name: a.Name})
	}
	for _, t := range b.Tags {
		entry.Categories = append(entry.Categories, Category{Term: t, Label: t})
	}

	summary := buildEntrySummary(b)
	if summary != "" {
		entry.Summary = &Text{Type: "text", Body: summary}
	}

	mimeType := b.File.MimeType
	if mimeType == "" {
		mimeType = "application/epub+zip"
	}
	entry.Links = append(entry.Links, Link{
		Rel:    RelAcquisition,
		Href:   "/opds/books/" + url.PathEscape(b.ID) + "/download",
		Type:   mimeType,
		Length: b.File.SizeBytes,
	})

	if b.Cover != nil {
		coverMime := b.Cover.MimeType
		if coverMime == "" {
			coverMime = "image/jpeg"
		}
		entry.Links = append(entry.Links,
			Link{
				Rel:  RelImage,
				Href: "/opds/books/" + url.PathEscape(b.ID) + "/cover",
				Type: coverMime,
			},
			Link{
				Rel:  RelThumbnail,
				Href: "/opds/books/" + url.PathEscape(b.ID) + "/thumbnail",
				Type: coverMime,
			},
		)
	}
	return entry
}

func buildEntrySummary(b catalog.Book) string {
	var parts []string
	if b.Series != "" {
		if b.SeriesIndex > 0 {
			parts = append(parts, fmt.Sprintf("Series: %s (#%g)", b.Series, b.SeriesIndex))
		} else {
			parts = append(parts, fmt.Sprintf("Series: %s", b.Series))
		}
	}
	if strings.TrimSpace(b.Summary) != "" {
		parts = append(parts, strings.TrimSpace(b.Summary))
	}
	return strings.Join(parts, "\n\n")
}

// BuildOpenSearch constructs the OpenSearch descriptor for native reader search.
func BuildOpenSearch(libraryTitle string) *OpenSearchDescription {
	return &OpenSearchDescription{
		Xmlns:       "http://a9.com/-/spec/opensearch/1.1/",
		ShortName:   libraryTitle,
		Description: "Search " + libraryTitle,
		InputEnc:    "UTF-8",
		OutputEnc:   "UTF-8",
		URLs: []OpenSearchURL{
			{
				Type:     MimeAcquisition,
				Template: "/opds/search?q={searchTerms}",
			},
		},
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return time.Now().UTC().Format(time.RFC3339)
	}
	return t.UTC().Format(time.RFC3339)
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}
