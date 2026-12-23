package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/JackLaBarba/opds/internal/catalog"
)

func TestLocalStoreCatalogOptimisticConcurrencyAndRangeReads(t *testing.T) {
	ctx := context.Background()
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}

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

	// Path traversal must be rejected.
	if _, _, err := store.OpenObject(ctx, "../secret", 0, -1); err == nil {
		t.Fatalf("expected error on path traversal")
	}
}
