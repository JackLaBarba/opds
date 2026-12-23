package admin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/JackLaBarba/opds/internal/catalog"
	"github.com/JackLaBarba/opds/internal/epub"
	"github.com/JackLaBarba/opds/internal/storage"
)

const (
	maxCatalogRetries   = 5
	maxRebuildEPUBBytes = 500 << 20 // 500 MiB cap per EPUB during rebuild-index
)

// AddOptions specifies optional metadata overrides when adding an EPUB.
type AddOptions struct {
	Title       string
	Authors     []string
	Series      string
	SeriesIndex *float64
	Tags        []string
	Summary     string
	Language    string
	Force       bool
}

// EditOptions specifies optional metadata updates for an existing book.
type EditOptions struct {
	Title       *string
	Authors     []string // non-nil replaces authors
	Series      *string
	SeriesIndex *float64
	Tags        []string // non-nil replaces tags
	Summary     *string
	Language    *string
	Publisher   *string
	Published   *string
	ISBN        *string
}

// AddBook parses a local EPUB, uploads its binary and covers, and updates catalog.json.
// Returns (book, skippedDuplicate, err).
func AddBook(ctx context.Context, store storage.Store, epubPath string, opts AddOptions) (*catalog.Book, bool, error) {
	meta, err := epub.ParseFile(epubPath)
	if err != nil {
		return nil, false, fmt.Errorf("parse %s: %w", epubPath, err)
	}

	// Pre-check for duplicate SHA-256 before uploading bytes.
	if !opts.Force {
		if existingCat, _, err := store.ReadCatalog(ctx); err == nil {
			if dup := existingCat.FindBySHA256(meta.SHA256); dup != nil {
				return dup, true, nil
			}
		} else if !errors.Is(err, storage.ErrNotFound) {
			return nil, false, fmt.Errorf("read catalog: %w", err)
		}
	}

	book := buildBookFromMeta(meta, opts)

	// Upload EPUB file.
	f, err := os.Open(epubPath)
	if err != nil {
		return nil, false, fmt.Errorf("open epub for upload: %w", err)
	}
	defer f.Close()

	if err := store.PutObject(ctx, book.File.Object, f, book.File.MimeType); err != nil {
		return nil, false, fmt.Errorf("upload epub: %w", err)
	}

	// Upload cover & thumbnail if extracted.
	if len(meta.CoverJPEG) > 0 && len(meta.ThumbJPEG) > 0 {
		fullKey := fmt.Sprintf("covers/%s/cover.jpg", book.ID)
		thumbKey := fmt.Sprintf("covers/%s/thumb.jpg", book.ID)
		if err := store.PutObject(ctx, fullKey, bytes.NewReader(meta.CoverJPEG), "image/jpeg"); err != nil {
			_ = store.DeleteObject(ctx, book.File.Object)
			return nil, false, fmt.Errorf("upload cover: %w", err)
		}
		if err := store.PutObject(ctx, thumbKey, bytes.NewReader(meta.ThumbJPEG), "image/jpeg"); err != nil {
			_ = store.DeleteObject(ctx, book.File.Object)
			_ = store.DeleteObject(ctx, fullKey)
			return nil, false, fmt.Errorf("upload thumbnail: %w", err)
		}
		book.Cover = &catalog.CoverInfo{
			FullObject:  fullKey,
			ThumbObject: thumbKey,
			MimeType:    "image/jpeg",
		}
	}

	// Atomically append to catalog.json with optimistic concurrency retry.
	var skipped *catalog.Book
	err = updateCatalog(ctx, store, func(cat *catalog.Catalog) (bool, error) {
		if !opts.Force {
			if dup := cat.FindBySHA256(book.SHA256); dup != nil {
				skipped = dup
				return false, nil
			}
		}
		cat.Books = append(cat.Books, book)
		return true, nil
	})
	if err != nil {
		// Best-effort cleanup of uploaded blobs if catalog update failed.
		_ = store.DeleteObject(ctx, book.File.Object)
		if book.Cover != nil {
			_ = store.DeleteObject(ctx, book.Cover.FullObject)
			_ = store.DeleteObject(ctx, book.Cover.ThumbObject)
		}
		return nil, false, err
	}
	if skipped != nil {
		// Another concurrent upload beat us with the same SHA-256; clean up orphan upload.
		_ = store.DeleteObject(ctx, book.File.Object)
		if book.Cover != nil {
			_ = store.DeleteObject(ctx, book.Cover.FullObject)
			_ = store.DeleteObject(ctx, book.Cover.ThumbObject)
		}
		return skipped, true, nil
	}

	return &book, false, nil
}

// ListBooks loads all books from catalog.json sorted by title.
func ListBooks(ctx context.Context, store storage.Store) ([]catalog.Book, error) {
	cat, _, err := store.ReadCatalog(ctx)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return cat.AllSorted(), nil
}

// EditBook updates metadata fields on an existing book in catalog.json.
func EditBook(ctx context.Context, store storage.Store, bookID string, opts EditOptions) (*catalog.Book, error) {
	var updated catalog.Book
	err := updateCatalog(ctx, store, func(cat *catalog.Catalog) (bool, error) {
		b, _ := cat.FindByID(bookID)
		if b == nil {
			return false, fmt.Errorf("book %q not found", bookID)
		}
		if opts.Title != nil {
			b.Title = strings.TrimSpace(*opts.Title)
			b.SortTitle = catalog.SortTitle(b.Title)
		}
		if opts.Authors != nil {
			b.Authors = makeAuthors(opts.Authors)
		}
		if opts.Series != nil {
			b.Series = strings.TrimSpace(*opts.Series)
		}
		if opts.SeriesIndex != nil {
			b.SeriesIndex = *opts.SeriesIndex
		}
		if opts.Tags != nil {
			b.Tags = cleanTags(opts.Tags)
		}
		if opts.Summary != nil {
			b.Summary = strings.TrimSpace(*opts.Summary)
		}
		if opts.Language != nil {
			b.Language = strings.TrimSpace(*opts.Language)
		}
		if opts.Publisher != nil {
			b.Publisher = strings.TrimSpace(*opts.Publisher)
		}
		if opts.Published != nil {
			b.Published = strings.TrimSpace(*opts.Published)
		}
		if opts.ISBN != nil {
			b.ISBN = strings.TrimSpace(*opts.ISBN)
		}
		b.File.Filename = catalog.SafeFilename(b.Title, b.Authors)
		updated = *b
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// RemoveBook removes a book from catalog.json and deletes its stored EPUB and covers.
func RemoveBook(ctx context.Context, store storage.Store, bookID string) (*catalog.Book, error) {
	var removed catalog.Book
	err := updateCatalog(ctx, store, func(cat *catalog.Catalog) (bool, error) {
		b, idx := cat.FindByID(bookID)
		if b == nil {
			return false, fmt.Errorf("book %q not found", bookID)
		}
		removed = *b
		cat.Books = append(cat.Books[:idx], cat.Books[idx+1:]...)
		return true, nil
	})
	if err != nil {
		return nil, err
	}

	_ = store.DeleteObject(ctx, removed.File.Object)
	if removed.Cover != nil {
		_ = store.DeleteObject(ctx, removed.Cover.FullObject)
		_ = store.DeleteObject(ctx, removed.Cover.ThumbObject)
	}
	return &removed, nil
}

// RebuildIndex scans books/ in storage, re-parses every EPUB, regenerates missing covers,
// and writes a fresh catalog.json. Works even if the existing catalog.json is corrupted.
func RebuildIndex(ctx context.Context, store storage.Store) (*catalog.Catalog, error) {
	existingByObj := make(map[string]catalog.Book)
	var existingGen int64
	if oldCat, gen, err := store.ReadCatalog(ctx); err == nil {
		existingGen = gen
		for _, b := range oldCat.Books {
			existingByObj[b.File.Object] = b
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		fmt.Fprintf(os.Stderr, "warning: existing catalog.json could not be parsed (%v); rebuilding from scratch\n", err)
		gen, genErr := store.CatalogGeneration(ctx)
		if genErr != nil && !errors.Is(genErr, storage.ErrNotFound) {
			return nil, fmt.Errorf("stat existing catalog: %w", genErr)
		}
		existingGen = gen
	}

	keys, err := store.ListPrefix(ctx, "books/")
	if err != nil {
		return nil, fmt.Errorf("list books/: %w", err)
	}

	usedIDs := make(map[string]bool)
	rebuilt := catalog.NewEmpty()
	for _, key := range keys {
		if !strings.HasSuffix(strings.ToLower(key), ".epub") {
			continue
		}
		meta, err := parseStoredEPUB(ctx, store, key)
		if err != nil {
			return nil, err
		}

		// Preserve existing ID and AddedAt if present and unused, or infer validated unused ID from books/<id>/...
		id := ""
		addedAt := time.Now().UTC()
		if prev, ok := existingByObj[key]; ok && isValidBookID(prev.ID) && !usedIDs[prev.ID] {
			id = prev.ID
			addedAt = prev.AddedAt
		} else {
			parts := strings.Split(path.Clean(key), "/")
			if len(parts) >= 3 && parts[0] == "books" && isValidBookID(parts[1]) && !usedIDs[parts[1]] {
				id = parts[1]
			} else {
				id = catalog.NewID()
			}
		}
		usedIDs[id] = true

		book := catalog.Book{
			ID:          id,
			SHA256:      meta.SHA256,
			Title:       meta.Title,
			SortTitle:   meta.SortTitle,
			Authors:     meta.Authors,
			Series:      meta.Series,
			SeriesIndex: meta.SeriesIndex,
			Summary:     meta.Summary,
			Tags:        meta.Tags,
			Language:    meta.Language,
			Publisher:   meta.Publisher,
			Published:   meta.Published,
			ISBN:        meta.ISBN,
			AddedAt:     addedAt,
			File: catalog.FileInfo{
				Object:    key,
				Filename:  catalog.SafeFilename(meta.Title, meta.Authors),
				MimeType:  "application/epub+zip",
				SizeBytes: meta.SizeBytes,
			},
		}

		if len(meta.CoverJPEG) > 0 && len(meta.ThumbJPEG) > 0 {
			fullKey := fmt.Sprintf("covers/%s/cover.jpg", id)
			thumbKey := fmt.Sprintf("covers/%s/thumb.jpg", id)
			if err := store.PutObject(ctx, fullKey, bytes.NewReader(meta.CoverJPEG), "image/jpeg"); err != nil {
				return nil, fmt.Errorf("upload cover for %s: %w", id, err)
			}
			if err := store.PutObject(ctx, thumbKey, bytes.NewReader(meta.ThumbJPEG), "image/jpeg"); err != nil {
				return nil, fmt.Errorf("upload thumb for %s: %w", id, err)
			}
			book.Cover = &catalog.CoverInfo{
				FullObject:  fullKey,
				ThumbObject: thumbKey,
				MimeType:    "image/jpeg",
			}
		}

		rebuilt.Books = append(rebuilt.Books, book)
	}

	rebuilt.UpdatedAt = time.Now().UTC()
	if _, err := store.WriteCatalog(ctx, rebuilt, existingGen); err != nil {
		return nil, fmt.Errorf("write rebuilt catalog: %w", err)
	}
	return rebuilt, nil
}

func parseStoredEPUB(ctx context.Context, store storage.Store, key string) (*epub.Metadata, error) {
	rc, _, err := store.OpenObject(ctx, key, 0, -1)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", key, err)
	}
	defer rc.Close()

	tmp, err := os.CreateTemp("", "opds-rebuild-*.epub")
	if err != nil {
		return nil, fmt.Errorf("create temp file for %s: %w", key, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	n, err := io.Copy(tmp, io.LimitReader(rc, maxRebuildEPUBBytes+1))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", key, err)
	}
	if n > maxRebuildEPUBBytes {
		return nil, fmt.Errorf("epub %s exceeds max rebuild size of %d bytes", key, maxRebuildEPUBBytes)
	}

	meta, err := epub.ParseFile(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", key, err)
	}
	return meta, nil
}

func isValidBookID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

func buildBookFromMeta(meta *epub.Metadata, opts AddOptions) catalog.Book {
	id := catalog.NewID()

	title := meta.Title
	sortTitle := meta.SortTitle
	if strings.TrimSpace(opts.Title) != "" {
		title = strings.TrimSpace(opts.Title)
		sortTitle = catalog.SortTitle(title)
	}

	authors := meta.Authors
	if len(opts.Authors) > 0 {
		authors = makeAuthors(opts.Authors)
	}

	series := meta.Series
	if strings.TrimSpace(opts.Series) != "" {
		series = strings.TrimSpace(opts.Series)
	}
	seriesIdx := meta.SeriesIndex
	if opts.SeriesIndex != nil {
		seriesIdx = *opts.SeriesIndex
	}

	tags := meta.Tags
	if len(opts.Tags) > 0 {
		tags = cleanTags(opts.Tags)
	}

	summary := meta.Summary
	if strings.TrimSpace(opts.Summary) != "" {
		summary = strings.TrimSpace(opts.Summary)
	}

	lang := meta.Language
	if strings.TrimSpace(opts.Language) != "" {
		lang = strings.TrimSpace(opts.Language)
	}

	slug := catalog.TruncateRunes(catalog.Slugify(title), 80)
	if slug == "" {
		slug = "book"
	}

	return catalog.Book{
		ID:          id,
		SHA256:      meta.SHA256,
		Title:       title,
		SortTitle:   sortTitle,
		Authors:     authors,
		Series:      series,
		SeriesIndex: seriesIdx,
		Summary:     summary,
		Tags:        tags,
		Language:    lang,
		Publisher:   meta.Publisher,
		Published:   meta.Published,
		ISBN:        meta.ISBN,
		AddedAt:     time.Now().UTC(),
		File: catalog.FileInfo{
			Object:    fmt.Sprintf("books/%s/%s.epub", id, slug),
			Filename:  catalog.SafeFilename(title, authors),
			MimeType:  "application/epub+zip",
			SizeBytes: meta.SizeBytes,
		},
	}
}

func updateCatalog(ctx context.Context, store storage.Store, mutate func(*catalog.Catalog) (bool, error)) error {
	for attempt := 0; attempt < maxCatalogRetries; attempt++ {
		cat, gen, err := store.ReadCatalog(ctx)
		if errors.Is(err, storage.ErrNotFound) {
			cat = catalog.NewEmpty()
			gen = 0
		} else if err != nil {
			return fmt.Errorf("read catalog: %w", err)
		}

		changed, err := mutate(cat)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}

		cat.Version = catalog.CurrentVersion
		cat.UpdatedAt = time.Now().UTC()
		_, err = store.WriteCatalog(ctx, cat, gen)
		if errors.Is(err, storage.ErrPreconditionFailed) {
			continue
		}
		if err != nil {
			return fmt.Errorf("write catalog: %w", err)
		}
		return nil
	}
	return fmt.Errorf("failed to update catalog after %d retries due to concurrent writes", maxCatalogRetries)
}

func makeAuthors(names []string) []catalog.Author {
	var out []catalog.Author
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		out = append(out, catalog.Author{
			Name:     name,
			SortName: catalog.DefaultAuthorSortName(name),
			Slug:     catalog.Slugify(name),
		})
	}
	return out
}

func cleanTags(tags []string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, raw := range tags {
		t := strings.TrimSpace(raw)
		k := strings.ToLower(t)
		if t != "" && !seen[k] {
			seen[k] = true
			out = append(out, t)
		}
	}
	return out
}
