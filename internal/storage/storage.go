package storage

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/JackLaBarba/opds/internal/catalog"
)

const CatalogObjectKey = "catalog.json"

var (
	// ErrNotFound is returned when an object does not exist.
	ErrNotFound = errors.New("object not found")
	// ErrPreconditionFailed is returned when optimistic concurrency (If-Generation-Match) fails.
	ErrPreconditionFailed = errors.New("precondition failed: concurrent modification")
)

// ObjectMeta describes metadata for a stored binary object.
type ObjectMeta struct {
	Size        int64
	ContentType string
	ETag        string
	Updated     time.Time
}

// Store abstracts object storage across Google Cloud Storage and local disk.
type Store interface {
	// ReadCatalog loads catalog.json and returns its generation number.
	// Returns ErrNotFound if catalog.json does not exist yet.
	ReadCatalog(ctx context.Context) (*catalog.Catalog, int64, error)

	// CatalogGeneration returns the current generation of catalog.json without
	// downloading the payload. Returns 0, ErrNotFound if not yet created.
	CatalogGeneration(ctx context.Context) (int64, error)

	// WriteCatalog writes catalog.json atomically using optimistic concurrency.
	// If expectedGen == 0, requires the object to not exist yet.
	// Otherwise requires the current object generation to equal expectedGen.
	WriteCatalog(ctx context.Context, cat *catalog.Catalog, expectedGen int64) (int64, error)

	// PutObject uploads or overwrites an object at key.
	PutObject(ctx context.Context, key string, r io.Reader, contentType string) error

	// OpenObject opens an object for streaming. If offset > 0 or length >= 0,
	// opens a byte range [offset, offset+length). Pass offset=0, length=-1 for full read.
	OpenObject(ctx context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error)

	// ObjectMeta returns metadata for key without downloading its content.
	ObjectMeta(ctx context.Context, key string) (ObjectMeta, error)

	// DeleteObject removes key. Missing objects are treated as already deleted (nil error).
	DeleteObject(ctx context.Context, key string) error

	// ListPrefix lists all object keys under prefix.
	ListPrefix(ctx context.Context, prefix string) ([]string, error)

	// Close releases underlying client resources.
	Close() error
}
