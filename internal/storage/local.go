package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/JackLaBarba/opds/internal/catalog"
)

// LocalStore implements Store on a local directory for development and testing.
type LocalStore struct {
	root string
	mu   sync.Mutex
}

// NewLocalStore creates a LocalStore rooted at dir, creating it if needed.
func NewLocalStore(dir string) (*LocalStore, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve local store dir: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("create local store dir: %w", err)
	}
	return &LocalStore{root: abs}, nil
}

func (s *LocalStore) safePath(key string) (string, error) {
	cleaned := filepath.Clean("/" + key)
	rel := strings.TrimPrefix(cleaned, "/")
	if rel == "" || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("invalid object key %q", key)
	}
	full := filepath.Join(s.root, filepath.FromSlash(rel))
	if !strings.HasPrefix(full, s.root+string(filepath.Separator)) && full != s.root {
		return "", fmt.Errorf("key escapes root: %q", key)
	}
	return full, nil
}

func (s *LocalStore) CatalogGeneration(_ context.Context) (int64, error) {
	p, err := s.safePath(CatalogObjectKey)
	if err != nil {
		return 0, err
	}
	fi, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return fi.ModTime().UnixNano(), nil
}

func (s *LocalStore) ReadCatalog(_ context.Context) (*catalog.Catalog, int64, error) {
	p, err := s.safePath(CatalogObjectKey)
	if err != nil {
		return nil, 0, err
	}
	fi, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	data, err := os.ReadFile(p)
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
	return &cat, fi.ModTime().UnixNano(), nil
}

func (s *LocalStore) WriteCatalog(_ context.Context, cat *catalog.Catalog, expectedGen int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	p, err := s.safePath(CatalogObjectKey)
	if err != nil {
		return 0, err
	}

	fi, statErr := os.Stat(p)
	if expectedGen == 0 {
		if statErr == nil {
			return 0, ErrPreconditionFailed
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return 0, statErr
		}
	} else {
		if errors.Is(statErr, os.ErrNotExist) {
			return 0, ErrPreconditionFailed
		}
		if statErr != nil {
			return 0, statErr
		}
		if fi.ModTime().UnixNano() != expectedGen {
			return 0, ErrPreconditionFailed
		}
	}

	data, err := json.MarshalIndent(cat, "", "  ")
	if err != nil {
		return 0, err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(s.root, ".catalog-*.tmp")
	if err != nil {
		return 0, err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return 0, err
	}
	if err := os.Rename(tmpPath, p); err != nil {
		os.Remove(tmpPath)
		return 0, err
	}
	newFI, err := os.Stat(p)
	if err != nil {
		return 0, err
	}
	return newFI.ModTime().UnixNano(), nil
}

func (s *LocalStore) PutObject(_ context.Context, key string, r io.Reader, _ string) error {
	p, err := s.safePath(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".obj-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, p); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

func (s *LocalStore) ObjectMeta(_ context.Context, key string) (ObjectMeta, error) {
	p, err := s.safePath(key)
	if err != nil {
		return ObjectMeta{}, err
	}
	fi, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return ObjectMeta{}, ErrNotFound
	}
	if err != nil {
		return ObjectMeta{}, err
	}
	return localMeta(key, fi), nil
}

func (s *LocalStore) OpenObject(_ context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error) {
	p, err := s.safePath(key)
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ObjectMeta{}, ErrNotFound
	}
	if err != nil {
		return nil, ObjectMeta{}, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, ObjectMeta{}, err
	}
	meta := localMeta(key, fi)
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			f.Close()
			return nil, ObjectMeta{}, err
		}
	}
	if length >= 0 {
		return &limitedReadCloser{Reader: io.LimitReader(f, length), Closer: f}, meta, nil
	}
	return f, meta, nil
}

func (s *LocalStore) DeleteObject(_ context.Context, key string) error {
	p, err := s.safePath(key)
	if err != nil {
		return err
	}
	err = os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *LocalStore) ListPrefix(_ context.Context, prefix string) ([]string, error) {
	var keys []string
	err := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(s.root, path)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if strings.HasPrefix(key, prefix) && !strings.HasPrefix(filepath.Base(path), ".") {
			keys = append(keys, key)
		}
		return nil
	})
	return keys, err
}

func (s *LocalStore) Close() error { return nil }

func localMeta(key string, fi os.FileInfo) ObjectMeta {
	ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(key)))
	if strings.HasSuffix(strings.ToLower(key), ".epub") {
		ct = "application/epub+zip"
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	h := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d", key, fi.Size(), fi.ModTime().UnixNano())))
	return ObjectMeta{
		Size:        fi.Size(),
		ContentType: ct,
		ETag:        `"` + hex.EncodeToString(h[:16]) + `"`,
		Updated:     fi.ModTime().UTC(),
	}
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}
