package catalog

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestHelpersAndGrouping(t *testing.T) {
	if got := SortTitle("The Left Hand of Darkness"); got != "Left Hand of Darkness" {
		t.Errorf("SortTitle = %q", got)
	}
	if got := SortTitle("A Wizard of Earthsea"); got != "Wizard of Earthsea" {
		t.Errorf("SortTitle = %q", got)
	}
	if got := DefaultAuthorSortName("Frank Herbert"); got != "Herbert, Frank" {
		t.Errorf("DefaultAuthorSortName = %q", got)
	}
	if got := DefaultAuthorSortName("Herbert, Frank"); got != "Herbert, Frank" {
		t.Errorf("DefaultAuthorSortName = %q", got)
	}
	if got := Slugify("Ursula K. Le Guin"); got != "ursula-k-le-guin" {
		t.Errorf("Slugify = %q", got)
	}
	if got := SafeFilename("Dune: Messiah?", []Author{{Name: "Frank/Herbert"}}); got != "Dune Messiah - Frank Herbert.epub" {
		t.Errorf("SafeFilename = %q", got)
	}

	id1 := NewID()
	id2 := NewID()
	if len(id1) != 26 || len(id2) != 26 || id1 == id2 {
		t.Errorf("unexpected IDs: %q %q", id1, id2)
	}

	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	cat := &Catalog{
		Version:   1,
		UpdatedAt: t2,
		Books: []Book{
			{
				ID:          "B2",
				Title:       "Dune Messiah",
				SortTitle:   "Dune Messiah",
				Authors:     []Author{{Name: "Frank Herbert", SortName: "Herbert, Frank", Slug: "frank-herbert"}},
				Series:      "Dune Chronicles",
				SeriesIndex: 2,
				Tags:        []string{"Sci-Fi"},
				AddedAt:     t2,
			},
			{
				ID:          "B1",
				Title:       "Dune",
				SortTitle:   "Dune",
				Authors:     []Author{{Name: "Frank Herbert", SortName: "Herbert, Frank", Slug: "frank-herbert"}},
				Series:      "Dune Chronicles",
				SeriesIndex: 1,
				Tags:        []string{"Sci-Fi", "Classic"},
				AddedAt:     t1,
			},
		},
	}

	recent := cat.Recent()
	if recent[0].ID != "B2" || recent[1].ID != "B1" {
		t.Errorf("Recent order wrong: %+v", recent)
	}

	seriesName, inSeries := cat.BooksBySeriesSlug("dune-chronicles")
	if seriesName != "Dune Chronicles" || len(inSeries) != 2 || inSeries[0].ID != "B1" || inSeries[1].ID != "B2" {
		t.Errorf("Series order wrong: %q %+v", seriesName, inSeries)
	}

	if hits := cat.Search("herbert classic"); len(hits) != 1 || hits[0].ID != "B1" {
		t.Errorf("Search('herbert classic') = %+v", hits)
	}
}

type fakeReader struct {
	gen   atomic.Int64
	reads atomic.Int32
	cat   *Catalog
}

var errFakeNotFound = errors.New("not found")

func (f *fakeReader) CatalogGeneration(context.Context) (int64, error) {
	return f.gen.Load(), nil
}

func (f *fakeReader) ReadCatalog(context.Context) (*Catalog, int64, error) {
	f.reads.Add(1)
	return f.cat, f.gen.Load(), nil
}

func TestCacheReloadsOnGenerationChange(t *testing.T) {
	r := &fakeReader{cat: &Catalog{Version: 1, Books: []Book{{ID: "1", Title: "V1"}}}}
	r.gen.Store(10)

	cache := NewCache(r, errFakeNotFound, 15*time.Millisecond)
	cat, err := cache.Get(context.Background())
	if err != nil || len(cat.Books) != 1 || cat.Books[0].Title != "V1" {
		t.Fatalf("first Get = (%+v, %v)", cat, err)
	}

	// Within TTL, no extra read.
	_, _ = cache.Get(context.Background())
	if r.reads.Load() != 1 {
		t.Fatalf("expected 1 read within TTL, got %d", r.reads.Load())
	}

	// After TTL with same generation, still no extra ReadCatalog.
	time.Sleep(20 * time.Millisecond)
	_, _ = cache.Get(context.Background())
	if r.reads.Load() != 1 {
		t.Fatalf("expected 1 read when generation unchanged, got %d", r.reads.Load())
	}

	// Bump generation -> cache reloads automatically.
	r.cat = &Catalog{Version: 1, Books: []Book{{ID: "1", Title: "V2"}}}
	r.gen.Store(11)
	time.Sleep(20 * time.Millisecond)
	cat, err = cache.Get(context.Background())
	if err != nil || cat.Books[0].Title != "V2" || r.reads.Load() != 2 {
		t.Fatalf("expected reload to V2 (2 reads), got %+v reads=%d err=%v", cat, r.reads.Load(), err)
	}

	// M-7: Cancelled caller context must not fail catalog retrieval.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	time.Sleep(20 * time.Millisecond)
	cat, err = cache.Get(cancelledCtx)
	if err != nil || cat.Books[0].Title != "V2" {
		t.Fatalf("expected cache Get to succeed with cancelled caller ctx, got %+v err=%v", cat, err)
	}
}

func TestSafeFilenameUTF8Truncation(t *testing.T) {
	// L-5: Multi-byte runes must never be split into invalid UTF-8.
	longJP := ""
	for i := 0; i < 150; i++ {
		longJP += "本"
	}
	fn := SafeFilename(longJP, nil)
	if len([]rune(fn)) > 125 {
		t.Fatalf("unexpectedly long filename: %d runes", len([]rune(fn)))
	}
	for _, r := range fn {
		if r == '\uFFFD' {
			t.Fatalf("filename contains invalid UTF-8 replacement rune: %q", fn)
		}
	}
}
