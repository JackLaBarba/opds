package catalog

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultRefreshTimeout = 10 * time.Second
	errorBackoffFloor     = 5 * time.Second
)

// Reader is the minimal storage subset needed by Cache to load and refresh catalog.json.
type Reader interface {
	ReadCatalog(ctx context.Context) (*Catalog, int64, error)
	CatalogGeneration(ctx context.Context) (int64, error)
}

// Cache holds the latest catalog in memory and reloads it when the underlying
// object's generation changes, using a lock-free fast path within refreshTTL.
type Cache struct {
	reader     Reader
	notFound   error
	refreshTTL time.Duration
	logger     *slog.Logger

	current     atomic.Pointer[Catalog]
	nextCheckNs atomic.Int64 // UnixNano timestamp after which refresh should be attempted

	mu         sync.Mutex
	generation int64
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
		logger:     slog.Default(),
	}
}

// SetLogger configures the logger used for transient refresh errors.
func (c *Cache) SetLogger(logger *slog.Logger) {
	if logger != nil {
		c.logger = logger
	}
}

// Get returns the current catalog, loading or refreshing from storage as needed.
// The hot path is completely lock-free. Refreshes run under a detached bounded context
// so a cancelled client request never aborts a shared GCS reload.
func (c *Cache) Get(_ context.Context) (*Catalog, error) {
	now := time.Now()
	cat := c.current.Load()
	if cat != nil && now.UnixNano() < c.nextCheckNs.Load() {
		return cat, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now = time.Now()
	cat = c.current.Load()
	if cat != nil && now.UnixNano() < c.nextCheckNs.Load() {
		return cat, nil
	}

	refreshCtx, cancel := context.WithTimeout(context.Background(), defaultRefreshTimeout)
	defer cancel()

	if cat != nil {
		gen, err := c.reader.CatalogGeneration(refreshCtx)
		if errors.Is(err, c.notFound) {
			empty := NewEmpty()
			c.current.Store(empty)
			c.generation = 0
			c.nextCheckNs.Store(time.Now().Add(c.refreshTTL).UnixNano())
			return empty, nil
		}
		if err != nil {
			c.logger.Warn("catalog generation check failed; serving cached catalog", "err", err)
			c.nextCheckNs.Store(time.Now().Add(c.errorBackoff()).UnixNano())
			return cat, nil
		}
		if gen == c.generation {
			c.nextCheckNs.Store(time.Now().Add(c.refreshTTL).UnixNano())
			return cat, nil
		}
	}

	loaded, gen, err := c.reader.ReadCatalog(refreshCtx)
	if errors.Is(err, c.notFound) {
		empty := NewEmpty()
		c.current.Store(empty)
		c.generation = 0
		c.nextCheckNs.Store(time.Now().Add(c.refreshTTL).UnixNano())
		return empty, nil
	}
	if err != nil {
		c.logger.Error("catalog reload failed", "err", err)
		if cat != nil {
			c.nextCheckNs.Store(time.Now().Add(c.errorBackoff()).UnixNano())
			return cat, nil
		}
		return nil, err
	}
	c.current.Store(loaded)
	c.generation = gen
	c.nextCheckNs.Store(time.Now().Add(c.refreshTTL).UnixNano())
	return loaded, nil
}

func (c *Cache) errorBackoff() time.Duration {
	if c.refreshTTL < errorBackoffFloor {
		return c.refreshTTL
	}
	return errorBackoffFloor
}
