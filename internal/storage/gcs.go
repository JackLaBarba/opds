package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	gcs "cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"

	"github.com/JackLaBarba/opds/internal/catalog"
)

// GCSStore implements Store backed by a private Google Cloud Storage bucket.
type GCSStore struct {
	client *gcs.Client
	bucket *gcs.BucketHandle
}

// NewGCSStore initializes a GCS-backed Store using Application Default Credentials.
func NewGCSStore(ctx context.Context, bucketName string) (*GCSStore, error) {
	client, err := gcs.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("create gcs client: %w", err)
	}
	return &GCSStore{
		client: client,
		bucket: client.Bucket(bucketName),
	}, nil
}

func (s *GCSStore) CatalogGeneration(ctx context.Context) (int64, error) {
	attrs, err := s.bucket.Object(CatalogObjectKey).Attrs(ctx)
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return attrs.Generation, nil
}

func (s *GCSStore) ReadCatalog(ctx context.Context) (*catalog.Catalog, int64, error) {
	obj := s.bucket.Object(CatalogObjectKey)
	r, err := obj.NewReader(ctx)
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	defer r.Close()

	gen := r.Attrs.Generation
	data, err := io.ReadAll(io.LimitReader(r, 32<<20))
	if err != nil {
		return nil, 0, err
	}
	var cat catalog.Catalog
	if err := json.Unmarshal(data, &cat); err != nil {
		return nil, 0, fmt.Errorf("parse catalog.json: %w", err)
	}
	if cat.Books == nil {
		cat.Books = []catalog.Book{}
	}
	return &cat, gen, nil
}

func (s *GCSStore) WriteCatalog(ctx context.Context, cat *catalog.Catalog, expectedGen int64) (int64, error) {
	data, err := json.MarshalIndent(cat, "", "  ")
	if err != nil {
		return 0, err
	}
	data = append(data, '\n')

	obj := s.bucket.Object(CatalogObjectKey)
	var cond gcs.Conditions
	if expectedGen == 0 {
		cond.DoesNotExist = true
	} else {
		cond.GenerationMatch = expectedGen
	}

	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	w := obj.If(cond).NewWriter(wctx)
	w.ContentType = "application/json"
	w.CacheControl = "no-store"

	if _, err := w.Write(data); err != nil {
		cancel() // abort upload instead of committing partial data
		_ = w.Close()
		return 0, mapGCSError(err)
	}
	if err := w.Close(); err != nil {
		return 0, mapGCSError(err)
	}
	attrs := w.Attrs()
	if attrs == nil {
		return s.CatalogGeneration(ctx)
	}
	return attrs.Generation, nil
}

func (s *GCSStore) PutObject(ctx context.Context, key string, r io.Reader, contentType string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()

	w := s.bucket.Object(key).NewWriter(wctx)
	if contentType != "" {
		w.ContentType = contentType
	}
	if _, err := io.Copy(w, r); err != nil {
		cancel() // abort upload instead of committing partial data
		_ = w.Close()
		return err
	}
	return w.Close()
}

func (s *GCSStore) ObjectMeta(ctx context.Context, key string) (ObjectMeta, error) {
	if err := ValidateKey(key); err != nil {
		return ObjectMeta{}, err
	}
	attrs, err := s.bucket.Object(key).Attrs(ctx)
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return ObjectMeta{}, ErrNotFound
	}
	if err != nil {
		return ObjectMeta{}, err
	}
	return ObjectMeta{
		Size:        attrs.Size,
		ContentType: attrs.ContentType,
		ETag:        fmt.Sprintf(`"%d"`, attrs.Generation),
		Updated:     attrs.Updated.UTC(),
	}, nil
}

func (s *GCSStore) OpenObject(ctx context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error) {
	if err := ValidateKey(key); err != nil {
		return nil, ObjectMeta{}, err
	}
	obj := s.bucket.Object(key)
	var (
		r   *gcs.Reader
		err error
	)
	if offset > 0 || length >= 0 {
		r, err = obj.NewRangeReader(ctx, offset, length)
	} else {
		r, err = obj.NewReader(ctx)
	}
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return nil, ObjectMeta{}, ErrNotFound
	}
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	meta := ObjectMeta{
		Size:        r.Attrs.Size,
		ContentType: r.Attrs.ContentType,
		ETag:        fmt.Sprintf(`"%d"`, r.Attrs.Generation),
		Updated:     r.Attrs.LastModified.UTC(),
	}
	return r, meta, nil
}

func (s *GCSStore) DeleteObject(ctx context.Context, key string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	err := s.bucket.Object(key).Delete(ctx)
	if errors.Is(err, gcs.ErrObjectNotExist) {
		return nil
	}
	return err
}

func (s *GCSStore) ListPrefix(ctx context.Context, prefix string) ([]string, error) {
	it := s.bucket.Objects(ctx, &gcs.Query{Prefix: prefix})
	var keys []string
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		keys = append(keys, attrs.Name)
	}
	return keys, nil
}

func (s *GCSStore) Close() error {
	return s.client.Close()
}

func mapGCSError(err error) error {
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && apiErr.Code == http.StatusPreconditionFailed {
		return ErrPreconditionFailed
	}
	return err
}
