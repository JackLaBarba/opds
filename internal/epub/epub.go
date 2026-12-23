package epub

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/JackLaBarba/opds/internal/catalog"
)

const (
	maxXMLBytes    = 5 << 20    // 5 MiB guard for OPF / container XML
	maxCoverBytes  = 25 << 20   // 25 MiB guard for compressed cover image
	maxCoverDim    = 10000      // max decoded width or height in pixels
	maxCoverPixels = 40_000_000 // 40 MP pixel flood guard before image.Decode
	maxFullWidth   = 1200
	maxFullHeight  = 1600
	maxThumbWidth  = 300
	maxThumbHeight = 450
)

// Metadata contains extracted EPUB bibliographic metadata and cover images.
type Metadata struct {
	SHA256      string
	SizeBytes   int64
	Title       string
	SortTitle   string
	Authors     []catalog.Author
	Series      string
	SeriesIndex float64
	Summary     string
	Tags        []string
	Language    string
	Publisher   string
	Published   string
	ISBN        string
	CoverJPEG   []byte
	ThumbJPEG   []byte
}

// ParseFile parses an EPUB file on disk.
func ParseFile(filePath string) (*Metadata, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open epub: %w", err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat epub: %w", err)
	}

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, fmt.Errorf("hash epub: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek epub: %w", err)
	}

	meta, err := ParseReaderAt(f, fi.Size())
	if err != nil {
		return nil, err
	}
	meta.SHA256 = hex.EncodeToString(h.Sum(nil))
	meta.SizeBytes = fi.Size()
	return meta, nil
}

// ParseBytes parses an EPUB held in memory.
func ParseBytes(data []byte) (*Metadata, error) {
	sum := sha256.Sum256(data)
	meta, err := ParseReaderAt(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	meta.SHA256 = hex.EncodeToString(sum[:])
	meta.SizeBytes = int64(len(data))
	return meta, nil
}

// ParseReaderAt parses an EPUB archive from an io.ReaderAt.
func ParseReaderAt(r io.ReaderAt, size int64) (*Metadata, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, fmt.Errorf("open epub zip: %w", err)
	}

	files := make(map[string]*zip.File, len(zr.File))
	for _, zf := range zr.File {
		files[normalizeZipPath(zf.Name)] = zf
	}

	opfRef, err := findOPFPath(files)
	if err != nil {
		return nil, err
	}
	opfKey, opfFile, ok := lookupZipEntry(files, "", opfRef)
	if !ok {
		return nil, fmt.Errorf("opf file %q missing from archive", opfRef)
	}

	opfBytes, err := readZipFile(opfFile, maxXMLBytes)
	if err != nil {
		return nil, fmt.Errorf("read opf: %w", err)
	}

	pkg, err := parseOPF(opfBytes)
	if err != nil {
		return nil, fmt.Errorf("parse opf: %w", err)
	}

	meta := buildMetadata(pkg)

	// Extract and normalize cover image if present.
	if coverHref := findCoverHref(pkg); coverHref != "" {
		opfDir := path.Dir(opfKey)
		if opfDir == "." {
			opfDir = ""
		}
		if _, coverZF, ok := lookupZipEntry(files, opfDir, coverHref); ok {
			if raw, err := readZipFile(coverZF, maxCoverBytes); err == nil {
				if full, thumb, err := normalizeCover(raw); err == nil {
					meta.CoverJPEG = full
					meta.ThumbJPEG = thumb
				}
			}
		}
	}

	return meta, nil
}

func normalizeZipPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = path.Clean(p)
	p = strings.TrimPrefix(p, "/")
	if p == "." {
		return ""
	}
	return p
}

// lookupZipEntry resolves an EPUB URI reference (which may be percent-encoded or contain ?/#).
func lookupZipEntry(files map[string]*zip.File, baseDir, rawRef string) (string, *zip.File, bool) {
	ref := strings.TrimSpace(rawRef)
	if idx := strings.IndexAny(ref, "?#"); idx >= 0 {
		ref = ref[:idx]
	}
	ref = strings.ReplaceAll(ref, "\\", "/")
	candidates := []string{ref}
	if unescaped, err := url.PathUnescape(ref); err == nil && unescaped != ref {
		candidates = append(candidates, unescaped)
	}
	for _, c := range candidates {
		var joined string
		if strings.HasPrefix(c, "/") || baseDir == "" {
			joined = normalizeZipPath(c)
		} else {
			joined = normalizeZipPath(path.Join(baseDir, c))
		}
		if zf, ok := files[joined]; ok {
			return joined, zf, true
		}
	}
	return "", nil, false
}

type containerXML struct {
	Rootfiles []struct {
		FullPath  string `xml:"full-path,attr"`
		MediaType string `xml:"media-type,attr"`
	} `xml:"rootfiles>rootfile"`
}

func findOPFPath(files map[string]*zip.File) (string, error) {
	cf, ok := files["META-INF/container.xml"]
	if ok {
		raw, err := readZipFile(cf, maxXMLBytes)
		if err != nil {
			return "", fmt.Errorf("read container.xml: %w", err)
		}
		var c containerXML
		if err := xml.Unmarshal(raw, &c); err == nil {
			for _, rf := range c.Rootfiles {
				if rf.FullPath != "" {
					return rf.FullPath, nil
				}
			}
		}
	}
	// Fallback: look for any .opf file in the archive.
	for name := range files {
		if strings.HasSuffix(strings.ToLower(name), ".opf") {
			return name, nil
		}
	}
	return "", errors.New("no OPF package document found in EPUB")
}

type opfPackage struct {
	Titles      []opfText
	Creators    []opfCreator
	Descriptions []string
	Subjects    []string
	Languages   []string
	Publishers  []string
	Dates       []string
	Identifiers []opfIdentifier
	Metas       []opfMeta
	Manifest    []opfManifestItem
}

type opfText struct {
	ID    string
	Value string
}

type opfCreator struct {
	ID     string
	Role   string
	FileAs string
	Value  string
}

type opfIdentifier struct {
	ID     string
	Scheme string
	Value  string
}

type opfMeta struct {
	Name     string
	Content  string
	Property string
	Refines  string
	ID       string
	Value    string
}

type opfManifestItem struct {
	ID         string
	Href       string
	MediaType  string
	Properties string
}

// parseOPF uses streaming XML decoding so it tolerates arbitrary namespace prefixes
// across EPUB 2 and EPUB 3 files.
func parseOPF(data []byte) (*opfPackage, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	pkg := &opfPackage{}
	inMetadata := false
	inManifest := false

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}

		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			switch local {
			case "metadata":
				inMetadata = true
				continue
			case "manifest":
				inManifest = true
				continue
			}

			if inMetadata {
				switch local {
				case "title":
					val, err := readCharData(dec)
					if err != nil {
						return nil, err
					}
					if s := strings.TrimSpace(val); s != "" {
						pkg.Titles = append(pkg.Titles, opfText{ID: attr(t, "id"), Value: s})
					}
				case "creator":
					val, err := readCharData(dec)
					if err != nil {
						return nil, err
					}
					if s := strings.TrimSpace(val); s != "" {
						pkg.Creators = append(pkg.Creators, opfCreator{
							ID:     attr(t, "id"),
							Role:   strings.ToLower(attr(t, "role")),
							FileAs: strings.TrimSpace(attr(t, "file-as")),
							Value:  s,
						})
					}
				case "description":
					val, err := readCharData(dec)
					if err != nil {
						return nil, err
					}
					if s := strings.TrimSpace(val); s != "" {
						pkg.Descriptions = append(pkg.Descriptions, s)
					}
				case "subject":
					val, err := readCharData(dec)
					if err != nil {
						return nil, err
					}
					if s := strings.TrimSpace(val); s != "" {
						pkg.Subjects = append(pkg.Subjects, s)
					}
				case "language":
					val, err := readCharData(dec)
					if err != nil {
						return nil, err
					}
					if s := strings.TrimSpace(val); s != "" {
						pkg.Languages = append(pkg.Languages, s)
					}
				case "publisher":
					val, err := readCharData(dec)
					if err != nil {
						return nil, err
					}
					if s := strings.TrimSpace(val); s != "" {
						pkg.Publishers = append(pkg.Publishers, s)
					}
				case "date":
					val, err := readCharData(dec)
					if err != nil {
						return nil, err
					}
					if s := strings.TrimSpace(val); s != "" {
						pkg.Dates = append(pkg.Dates, s)
					}
				case "identifier":
					val, err := readCharData(dec)
					if err != nil {
						return nil, err
					}
					if s := strings.TrimSpace(val); s != "" {
						pkg.Identifiers = append(pkg.Identifiers, opfIdentifier{
							ID:     attr(t, "id"),
							Scheme: strings.ToLower(attr(t, "scheme")),
							Value:  s,
						})
					}
				case "meta":
					val, err := readCharData(dec)
					if err != nil {
						return nil, err
					}
					pkg.Metas = append(pkg.Metas, opfMeta{
						ID:       attr(t, "id"),
						Name:     strings.TrimSpace(attr(t, "name")),
						Content:  strings.TrimSpace(attr(t, "content")),
						Property: strings.TrimSpace(attr(t, "property")),
						Refines:  strings.TrimPrefix(strings.TrimSpace(attr(t, "refines")), "#"),
						Value:    strings.TrimSpace(val),
					})
				}
			} else if inManifest && local == "item" {
				pkg.Manifest = append(pkg.Manifest, opfManifestItem{
					ID:         attr(t, "id"),
					Href:       attr(t, "href"),
					MediaType:  strings.ToLower(attr(t, "media-type")),
					Properties: strings.ToLower(attr(t, "properties")),
				})
			}

		case xml.EndElement:
			switch strings.ToLower(t.Name.Local) {
			case "metadata":
				inMetadata = false
			case "manifest":
				inManifest = false
			}
		}
	}

	return pkg, nil
}

func readCharData(dec *xml.Decoder) (string, error) {
	var b strings.Builder
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			b.Write(t)
		}
	}
	return b.String(), nil
}

func attr(el xml.StartElement, localName string) string {
	for _, a := range el.Attr {
		if strings.EqualFold(a.Name.Local, localName) {
			return a.Value
		}
	}
	return ""
}

var (
	blockHTMLTagRe  = regexp.MustCompile(`(?i)</?(p|div|br|li|h[1-6]|blockquote|tr)[^>]*>`)
	inlineHTMLTagRe = regexp.MustCompile(`<[^>]*>`)
)

func stripHTML(s string) string {
	s = blockHTMLTagRe.ReplaceAllString(s, " ")
	s = inlineHTMLTagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

func buildMetadata(pkg *opfPackage) *Metadata {
	meta := &Metadata{}

	// Index EPUB 3 refines metadata by target element ID.
	refines := make(map[string]map[string]string)
	for _, m := range pkg.Metas {
		if m.Refines != "" && m.Property != "" && m.Value != "" {
			if refines[m.Refines] == nil {
				refines[m.Refines] = make(map[string]string)
			}
			refines[m.Refines][strings.ToLower(m.Property)] = m.Value
		}
	}

	if len(pkg.Titles) > 0 {
		meta.Title = pkg.Titles[0].Value
		if r := refines[pkg.Titles[0].ID]; r != nil && r["file-as"] != "" {
			meta.SortTitle = r["file-as"]
		}
	}
	if meta.Title == "" {
		meta.Title = "Untitled"
	}
	if meta.SortTitle == "" {
		meta.SortTitle = catalog.SortTitle(meta.Title)
	}

	// Authors: prefer creators with role "aut" or empty role; fall back to all creators.
	var authorCreators []opfCreator
	for _, c := range pkg.Creators {
		role := c.Role
		if role == "" && c.ID != "" {
			if r := refines[c.ID]; r != nil {
				role = strings.ToLower(r["role"])
			}
		}
		if role == "" || role == "aut" {
			authorCreators = append(authorCreators, c)
		}
	}
	if len(authorCreators) == 0 {
		authorCreators = pkg.Creators
	}
	for _, c := range authorCreators {
		sortName := c.FileAs
		if sortName == "" && c.ID != "" {
			if r := refines[c.ID]; r != nil {
				sortName = r["file-as"]
			}
		}
		if sortName == "" {
			sortName = catalog.DefaultAuthorSortName(c.Value)
		}
		meta.Authors = append(meta.Authors, catalog.Author{
			Name:     c.Value,
			SortName: sortName,
			Slug:     catalog.Slugify(c.Value),
		})
	}

	if len(pkg.Descriptions) > 0 {
		meta.Summary = stripHTML(pkg.Descriptions[0])
	}
	if len(pkg.Languages) > 0 {
		meta.Language = pkg.Languages[0]
	}
	if len(pkg.Publishers) > 0 {
		meta.Publisher = pkg.Publishers[0]
	}
	if len(pkg.Dates) > 0 {
		meta.Published = pkg.Dates[0]
	}

	// Deduplicated tags from dc:subject.
	seenTags := make(map[string]bool)
	for _, s := range pkg.Subjects {
		for _, part := range strings.Split(s, ",") {
			tag := strings.TrimSpace(part)
			key := strings.ToLower(tag)
			if tag != "" && !seenTags[key] {
				seenTags[key] = true
				meta.Tags = append(meta.Tags, tag)
			}
		}
	}

	// ISBN extraction.
	meta.ISBN = extractISBN(pkg.Identifiers)

	// Series extraction: EPUB 3 belongs-to-collection first, then Calibre EPUB 2 metas.
	for _, m := range pkg.Metas {
		if strings.EqualFold(m.Property, "belongs-to-collection") && m.Value != "" {
			meta.Series = m.Value
			if m.ID != "" {
				if r := refines[m.ID]; r != nil {
					if pos, err := parseFiniteFloat(r["group-position"]); err == nil {
						meta.SeriesIndex = pos
					}
				}
			}
			break
		}
	}
	if meta.Series == "" {
		for _, m := range pkg.Metas {
			switch strings.ToLower(m.Name) {
			case "calibre:series":
				meta.Series = m.Content
			case "calibre:series_index":
				if pos, err := parseFiniteFloat(m.Content); err == nil {
					meta.SeriesIndex = pos
				}
			}
		}
	}

	return meta
}

func parseFiniteFloat(s string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("invalid finite float")
	}
	return v, nil
}

var isbnDigitsRe = regexp.MustCompile(`[^0-9Xx]`)

func extractISBN(ids []opfIdentifier) string {
	for _, id := range ids {
		val := strings.TrimSpace(id.Value)
		lower := strings.ToLower(val)
		if id.Scheme == "isbn" || strings.HasPrefix(lower, "urn:isbn:") || strings.HasPrefix(lower, "isbn:") {
			cleaned := isbnDigitsRe.ReplaceAllString(val, "")
			if len(cleaned) == 10 || len(cleaned) == 13 {
				return strings.ToUpper(cleaned)
			}
		}
	}
	for _, id := range ids {
		cleaned := isbnDigitsRe.ReplaceAllString(id.Value, "")
		if len(cleaned) == 13 && (strings.HasPrefix(cleaned, "978") || strings.HasPrefix(cleaned, "979")) {
			return cleaned
		}
	}
	return ""
}

func findCoverHref(pkg *opfPackage) string {
	// 1. EPUB 3: manifest item with properties="cover-image"
	for _, item := range pkg.Manifest {
		for _, prop := range strings.Fields(item.Properties) {
			if prop == "cover-image" && item.Href != "" {
				return item.Href
			}
		}
	}
	// 2. EPUB 2: <meta name="cover" content="item-id"/>
	var coverID string
	for _, m := range pkg.Metas {
		if strings.EqualFold(m.Name, "cover") && m.Content != "" {
			coverID = m.Content
			break
		}
	}
	if coverID != "" {
		for _, item := range pkg.Manifest {
			if item.ID == coverID && strings.HasPrefix(item.MediaType, "image/") && item.Href != "" {
				return item.Href
			}
		}
		// Some EPUBs put the href directly in content.
		for _, item := range pkg.Manifest {
			if item.Href == coverID && strings.HasPrefix(item.MediaType, "image/") {
				return item.Href
			}
		}
	}
	// 3. Heuristic fallback: image manifest item with "cover" in ID or href.
	for _, item := range pkg.Manifest {
		if !strings.HasPrefix(item.MediaType, "image/") || item.Href == "" {
			continue
		}
		if strings.Contains(strings.ToLower(item.ID), "cover") || strings.Contains(strings.ToLower(item.Href), "cover") {
			return item.Href
		}
	}
	return ""
}

func normalizeCover(raw []byte) (fullJPEG []byte, thumbJPEG []byte, err error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, fmt.Errorf("inspect cover config: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxCoverDim || cfg.Height > maxCoverDim ||
		int64(cfg.Width)*int64(cfg.Height) > maxCoverPixels {
		return nil, nil, fmt.Errorf("cover dimensions %dx%d exceed safety limits", cfg.Width, cfg.Height)
	}

	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, err
	}

	fullImg := resizeToFit(src, maxFullWidth, maxFullHeight)
	thumbImg := resizeToFit(src, maxThumbWidth, maxThumbHeight)

	var fullBuf bytes.Buffer
	if err := jpeg.Encode(&fullBuf, fullImg, &jpeg.Options{Quality: 88}); err != nil {
		return nil, nil, err
	}
	var thumbBuf bytes.Buffer
	if err := jpeg.Encode(&thumbBuf, thumbImg, &jpeg.Options{Quality: 82}); err != nil {
		return nil, nil, err
	}
	return fullBuf.Bytes(), thumbBuf.Bytes(), nil
}

func resizeToFit(src image.Image, maxW, maxH int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return src
	}

	newW, newH := w, h
	if maxW > 0 && newW > maxW {
		newH = int(float64(newH) * float64(maxW) / float64(newW))
		newW = maxW
	}
	if maxH > 0 && newH > maxH {
		newW = int(float64(newW) * float64(maxH) / float64(newH))
		newH = maxH
	}
	if newW < 1 {
		newW = 1
	}
	if newH < 1 {
		newH = 1
	}
	if newW == w && newH == h {
		return src
	}

	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	return dst
}

func readZipFile(zf *zip.File, maxBytes int64) ([]byte, error) {
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("zip entry %q exceeds max size of %d bytes", zf.Name, maxBytes)
	}
	return data, nil
}
