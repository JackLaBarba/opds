package admin

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/JackLaBarba/opds/internal/auth"
	"github.com/JackLaBarba/opds/internal/storage"
)

func writeSampleEPUB(t *testing.T, dir, filename, title, author string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name, content string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(content))
	}
	add("mimetype", "application/epub+zip")
	add("META-INF/container.xml", `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`)
	add("content.opf", `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="3.0"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title>`+title+`</dc:title><dc:creator>`+author+`</dc:creator></metadata><manifest/></package>`)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, filename)
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAddEditRebuildAndRemoveBook(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srcDir := t.TempDir()
	epubPath := writeSampleEPUB(t, srcDir, "neuromancer.epub", "Neuromancer", "William Gibson")

	// 1. Add book
	book, status, err := AddBook(ctx, store, epubPath, AddOptions{Tags: []string{"Cyberpunk"}})
	if err != nil || status != AddCreated {
		t.Fatalf("AddBook = (%v, %v, %v)", book, status, err)
	}
	if book.Title != "Neuromancer" || len(book.Tags) != 1 || book.Tags[0] != "Cyberpunk" {
		t.Fatalf("unexpected book: %+v", book)
	}

	// 2. Duplicate add with identical SHA-256 should be skipped
	dup, status, err := AddBook(ctx, store, epubPath, AddOptions{})
	if err != nil || status != AddSkipped || dup.ID != book.ID {
		t.Fatalf("expected duplicate skip for %s, got (%v, %v, %v)", book.ID, dup, status, err)
	}

	// 3. Edit metadata
	newTitle := "Neuromancer (Anniversary Edition)"
	edited, err := EditBook(ctx, store, book.ID, EditOptions{
		Title: &newTitle,
		Tags:  []string{"Cyberpunk", "Sci-Fi"},
	})
	if err != nil {
		t.Fatalf("EditBook: %v", err)
	}
	if edited.Title != newTitle || len(edited.Tags) != 2 {
		t.Fatalf("unexpected edited book: %+v", edited)
	}

	// 4. Rebuild index preserves book ID from books/<id>/...
	rebuilt, err := RebuildIndex(ctx, store)
	if err != nil || len(rebuilt.Books) != 1 || rebuilt.Books[0].ID != book.ID {
		t.Fatalf("RebuildIndex = (%+v, %v)", rebuilt, err)
	}

	// 5. Remove book deletes catalog entry and stored EPUB
	if _, err := RemoveBook(ctx, store, book.ID); err != nil {
		t.Fatalf("RemoveBook: %v", err)
	}
	books, err := ListBooks(ctx, store)
	if err != nil || len(books) != 0 {
		t.Fatalf("expected empty catalog after remove, got %d (%v)", len(books), err)
	}
}

func TestLocalUsersBackendLifecycle(t *testing.T) {
	ctx := context.Background()
	backend := NewLocalUsersBackend(filepath.Join(t.TempDir(), "users.json"))

	if err := AddOrUpdateUser(ctx, backend, "alice\x00bad", "valid-password-123!"); err == nil {
		t.Fatalf("expected error for username with NUL control char")
	}
	if err := AddOrUpdateUser(ctx, backend, "alice", "short"); err == nil {
		t.Fatalf("expected error for short password")
	}

	if err := AddOrUpdateUser(ctx, backend, "alice", "strong-password-123!"); err != nil {
		t.Fatalf("AddOrUpdateUser: %v", err)
	}
	users, err := ListUsers(ctx, backend)
	if err != nil || len(users) != 1 || users[0].Username != "alice" {
		t.Fatalf("ListUsers = (%+v, %v)", users, err)
	}

	uf, err := backend.ReadUsers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := auth.VerifyPassword("strong-password-123!", uf.Users["alice"].Hash)
	if err != nil || !ok {
		t.Fatalf("stored hash failed verification: ok=%v err=%v", ok, err)
	}

	if err := RemoveUser(ctx, backend, "alice"); err != nil {
		t.Fatalf("RemoveUser: %v", err)
	}
	users, _ = ListUsers(ctx, backend)
	if len(users) != 0 {
		t.Fatalf("expected 0 users, got %d", len(users))
	}
}

func TestRebuildIndexRecoversFromCorruptedCatalogAndDuplicateDirs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := storage.NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srcDir := t.TempDir()
	p1 := writeSampleEPUB(t, srcDir, "a.epub", "Book A", "Author A")
	p2 := writeSampleEPUB(t, srcDir, "b.epub", "Book B", "Author B")

	// Place two EPUBs under the same books/SHAREDID/ directory and corrupt catalog.json.
	for name, p := range map[string]string{"books/SHAREDID/a.epub": p1, "books/SHAREDID/b.epub": p2} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.PutObject(ctx, name, bytes.NewReader(data), "application/epub+zip"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "catalog.json"), []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}

	rebuilt, err := RebuildIndex(ctx, store)
	if err != nil {
		t.Fatalf("RebuildIndex failed on corrupted catalog: %v", err)
	}
	if len(rebuilt.Books) != 2 {
		t.Fatalf("expected 2 books, got %d", len(rebuilt.Books))
	}
	if rebuilt.Books[0].ID == rebuilt.Books[1].ID {
		t.Fatalf("expected distinct IDs for books sharing a folder, got duplicate %q", rebuilt.Books[0].ID)
	}
}

func writeCustomEPUB(t *testing.T, dir, filename, title, author, isbn, series, seriesIdx, extraFile string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name, content string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(content))
	}
	add("mimetype", "application/epub+zip")
	add("META-INF/container.xml", `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`)
	metaExtra := ""
	if isbn != "" {
		metaExtra += `<dc:identifier id="isbn">urn:isbn:` + isbn + `</dc:identifier>`
	}
	if series != "" {
		metaExtra += `<meta name="calibre:series" content="` + series + `"/>`
	}
	if seriesIdx != "" {
		metaExtra += `<meta name="calibre:series_index" content="` + seriesIdx + `"/>`
	}
	add("content.opf", `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="2.0"><metadata xmlns:dc="http://purl.org/dc/elements/1.1/">`+
		`<dc:title>`+title+`</dc:title><dc:creator>`+author+`</dc:creator>`+metaExtra+`</metadata><manifest/></package>`)
	if extraFile != "" {
		add("META-INF/calibre_bookmarks.txt", extraFile)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, filename)
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAddBookUpsertsModifiedEPUBInPlace(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srcDir := t.TempDir()

	// 1. Add initial book with ISBN and no series.
	v1Path := writeCustomEPUB(t, srcDir, "vor-v1.epub", "The Vor Game", "Lois McMaster Bujold", "978-0-671-72066-7", "", "", "")
	b1, status, err := AddBook(ctx, store, v1Path, AddOptions{})
	if err != nil || status != AddCreated {
		t.Fatalf("v1 AddBook = (%v, %v, %v)", b1, status, err)
	}

	// 2. Simulate Calibre editing series + writing calibre_bookmarks.txt (different SHA-256).
	v2Path := writeCustomEPUB(t, srcDir, "vor-v2.epub", "The Vor Game", "Lois McMaster Bujold", "978-0-671-72066-7", "Vorkosigan Saga", "7", "bookmark-data")
	b2, status, err := AddBook(ctx, store, v2Path, AddOptions{})
	if err != nil || status != AddUpdated {
		t.Fatalf("v2 AddBook expected AddUpdated, got (%v, %v, %v)", b2, status, err)
	}
	if b2.ID != b1.ID || !b2.AddedAt.Equal(b1.AddedAt) {
		t.Fatalf("expected preserved ID/AddedAt (%s, %v), got (%s, %v)", b1.ID, b1.AddedAt, b2.ID, b2.AddedAt)
	}
	if b2.Series != "Vorkosigan Saga" || b2.SeriesIndex != 7 {
		t.Fatalf("expected updated series metadata, got %q #%v", b2.Series, b2.SeriesIndex)
	}

	// 3. Re-add with renamed title but same ISBN (un-hyphenated) -> updates in place & cleans old blob.
	v3Path := writeCustomEPUB(t, srcDir, "vor-v3.epub", "The Vor Game (Revised)", "Lois McMaster Bujold", "9780671720667", "Vorkosigan Saga", "7", "bookmark-data-2")
	b3, status, err := AddBook(ctx, store, v3Path, AddOptions{})
	if err != nil || status != AddUpdated {
		t.Fatalf("v3 AddBook expected AddUpdated, got (%v, %v, %v)", b3, status, err)
	}
	if b3.ID != b1.ID || b3.Title != "The Vor Game (Revised)" {
		t.Fatalf("unexpected v3 book: %+v", b3)
	}
	if b3.File.Object == b1.File.Object {
		t.Fatalf("expected new object slug after title rename")
	}
	if _, err := store.ObjectMeta(ctx, b1.File.Object); err == nil {
		t.Fatalf("expected old object %q to be deleted after title rename", b1.File.Object)
	}

	// 4. Book with no ISBN matches by normalized Title + Author when modified.
	noISBN1 := writeCustomEPUB(t, srcDir, "pd1.epub", "Sherlock Holmes", "Arthur Conan Doyle", "", "", "", "")
	p1, status, err := AddBook(ctx, store, noISBN1, AddOptions{})
	if err != nil || status != AddCreated {
		t.Fatalf("noISBN1 AddBook = (%v, %v, %v)", p1, status, err)
	}
	noISBN2 := writeCustomEPUB(t, srcDir, "pd2.epub", "Sherlock Holmes", "Arthur Conan Doyle", "", "Holmes", "1", "bookmark")
	p2, status, err := AddBook(ctx, store, noISBN2, AddOptions{})
	if err != nil || status != AddUpdated || p2.ID != p1.ID || p2.Series != "Holmes" {
		t.Fatalf("noISBN2 AddBook = (%+v, %v, %v)", p2, status, err)
	}

	books, err := ListBooks(ctx, store)
	if err != nil || len(books) != 2 {
		t.Fatalf("expected exactly 2 books after in-place updates, got %d (%v)", len(books), err)
	}

	// 5. --force still allows creating a duplicate when explicitly requested.
	b4, status, err := AddBook(ctx, store, v3Path, AddOptions{Force: true})
	if err != nil || status != AddCreated || b4.ID == b1.ID {
		t.Fatalf("expected --force to create distinct book, got (%v, %v, %v)", b4, status, err)
	}
	books, _ = ListBooks(ctx, store)
	if len(books) != 3 {
		t.Fatalf("expected 3 books after --force, got %d", len(books))
	}
}

