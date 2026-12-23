package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/JackLaBarba/opds/internal/catalog"
)

func TestLocalStoreCatalogOptimisticConcurrencyAndRangeReads(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	store, err := NewLocalStore(rootDir)
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}
	defer store.Close()

	if _, _, err := store.ReadCatalog(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	cat := catalog.NewEmpty()
	cat.Books = append(cat.Books, catalog.Book{ID: "B1", Title: "Dune"})

	gen1, err := store.WriteCatalog(ctx, cat, 0)
	if err != nil {
		t.Fatalf("initial WriteCatalog: %v", err)
	}

	// Second write expecting non-existence must fail.
	if _, err := store.WriteCatalog(ctx, cat, 0); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed on duplicate create, got %v", err)
	}

	// Valid update with matching gen1 succeeds.
	cat.Books = append(cat.Books, catalog.Book{ID: "B2", Title: "Dune Messiah"})
	gen2, err := store.WriteCatalog(ctx, cat, gen1)
	if err != nil {
		t.Fatalf("second WriteCatalog: %v", err)
	}
	if gen2 == 0 {
		t.Fatalf("expected non-zero generation")
	}

	loaded, readGen, err := store.ReadCatalog(ctx)
	if err != nil || readGen != gen2 || len(loaded.Books) != 2 {
		t.Fatalf("ReadCatalog = (%v, %d, %v)", loaded, readGen, err)
	}

	// Put and range-read object.
	payload := []byte("0123456789abcdef")
	if err := store.PutObject(ctx, "books/B1/dune.epub", bytes.NewReader(payload), "application/epub+zip"); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	rc, meta, err := store.OpenObject(ctx, "books/B1/dune.epub", 4, 6)
	if err != nil {
		t.Fatalf("OpenObject range: %v", err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "456789" {
		t.Fatalf("range read = %q, want %q", string(got), "456789")
	}
	if meta.Size != int64(len(payload)) || meta.ContentType != "application/epub+zip" {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	// M-2: Path traversal against an EXISTING file must fail with ErrInvalidKey (not collapse!).
	badKeys := []string{
		"../catalog.json",
		"books/../catalog.json",
		"/catalog.json",
		"books\\B1\\dune.epub",
		"books/./B1/dune.epub",
		"books/B1/dune\x00.epub",
	}
	for _, k := range badKeys {
		if _, _, err := store.OpenObject(ctx, k, 0, -1); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("OpenObject(%q) = %v, want ErrInvalidKey", k, err)
		}
		if err := store.PutObject(ctx, k, bytes.NewReader(payload), ""); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("PutObject(%q) = %v, want ErrInvalidKey", k, err)
		}
	}

	// M-2: Directory access returns ErrNotFound.
	if _, err := store.ObjectMeta(ctx, "books/B1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ObjectMeta on directory = %v, want ErrNotFound", err)
	}

	// M-2: Symlink pointing outside rootDir is blocked by os.Root.
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(rootDir, "books", "escape.epub")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.OpenObject(ctx, "books/escape.epub", 0, -1); err == nil {
		t.Fatalf("expected symlink escape outside rootDir to fail")
	}
}
