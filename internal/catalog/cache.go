package catalog

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Reader is the minimal storage subset needed by Cache to load and refresh catalog.json.
type Reader interface {
	ReadCatalog(ctx context.Context) (*Catalog, int64, error)
	CatalogGeneration(ctx context.Context) (int64, error)
}

// Cache holds the latest catalog in memory and reloads it when the underlying
// object's generation changes, checking at most once per refreshTTL.
type Cache struct {
	reader     Reader
	notFound   error
	refreshTTL time.Duration

	current atomic.Pointer[Catalog]

	mu          sync.Mutex
	generation  int64
	lastChecked time.Time
}

// NewCache creates a Cache that checks for updates at most once per refreshTTL.
func NewCache(reader Reader, notFoundErr error, refreshTTL time.Duration) *Cache {
	if refreshTTL <= 0 {
		refreshTTL = 30 * time.Second
	}
	return &Cache{
		reader:     reader,
		notFound:   notFoundErr,
		refreshTTL: refreshTTL,
	}
}

// Get returns the current catalog, loading or refreshing from storage as needed.
// If catalog.json does not exist yet, returns an empty catalog without error.
func (c *Cache) Get(ctx context.Context) (*Catalog, error) {
	cat := c.current.Load()
	now := time.Now()

	c.mu.Lock()
	needsCheck := cat == nil || now.Sub(c.lastChecked) >= c.refreshTTL
	if !needsCheck {
		c.mu.Unlock()
		return cat, nil
	}
	defer c.mu.Unlock()

	// Re-check after acquiring lock in case another goroutine just refreshed.
	cat = c.current.Load()
	if cat != nil && time.Since(c.lastChecked) < c.refreshTTL {
		return cat, nil
	}

	if cat != nil {
		gen, err := c.reader.CatalogGeneration(ctx)
		if errors.Is(err, c.notFound) {
			empty := NewEmpty()
			c.current.Store(empty)
			c.generation = 0
			c.lastChecked = time.Now()
			return empty, nil
		}
		if err != nil {
			// Serve stale catalog on transient metadata error rather than failing the request.
			return cat, nil
		}
		if gen == c.generation {
			c.lastChecked = time.Now()
			return cat, nil
		}
	}

	loaded, gen, err := c.reader.ReadCatalog(ctx)
	if errors.Is(err, c.notFound) {
		empty := NewEmpty()
		c.current.Store(empty)
		c.generation = 0
		c.lastChecked = time.Now()
		return empty, nil
	}
	if err != nil {
		if cat != nil {
			return cat, nil
		}
		return nil, err
	}
	c.current.Store(loaded)
	c.generation = gen
	c.lastChecked = time.Now()
	return loaded, nil
}
