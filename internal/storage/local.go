package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/JackLaBarba/opds/internal/catalog"
)

// LocalStore implements Store on a local directory using os.Root for kernel-enforced
// path and symlink confinement.
type LocalStore struct {
	rootDir string
	root    *os.Root
	mu      sync.Mutex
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
	r, err := os.OpenRoot(abs)
	if err != nil {
		return nil, fmt.Errorf("open root %s: %w", abs, err)
	}
	return &LocalStore{rootDir: abs, root: r}, nil
}

func (s *LocalStore) CatalogGeneration(_ context.Context) (int64, error) {
	fi, err := s.root.Stat(CatalogObjectKey)
	if errors.Is(err, os.ErrNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if fi.IsDir() {
		return 0, ErrInvalidKey
	}
	return fi.ModTime().UnixNano(), nil
}

func (s *LocalStore) ReadCatalog(_ context.Context) (*catalog.Catalog, int64, error) {
	f, err := s.root.Open(CatalogObjectKey)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if fi.IsDir() {
		return nil, 0, ErrInvalidKey
	}
	data, err := io.ReadAll(io.LimitReader(f, 32<<20))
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

	fi, statErr := s.root.Stat(CatalogObjectKey)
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

	tmpName := ".catalog-" + randomSuffix() + ".tmp"
	tmp, err := s.root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = s.root.Remove(tmpName)
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		_ = s.root.Remove(tmpName)
		return 0, err
	}
	if err := s.root.Rename(tmpName, CatalogObjectKey); err != nil {
		_ = s.root.Remove(tmpName)
		return 0, err
	}
	newFI, err := s.root.Stat(CatalogObjectKey)
	if err != nil {
		return 0, err
	}
	gen := newFI.ModTime().UnixNano()
	if expectedGen > 0 && gen <= expectedGen {
		bumped := time.Unix(0, expectedGen+1)
		if err := os.Chtimes(filepath.Join(s.rootDir, CatalogObjectKey), bumped, bumped); err == nil {
			if bumpedFI, err := s.root.Stat(CatalogObjectKey); err == nil {
				gen = bumpedFI.ModTime().UnixNano()
			}
		}
	}
	return gen, nil
}

func (s *LocalStore) PutObject(_ context.Context, key string, r io.Reader, _ string) error {
	if err := ValidateKey(key); err != nil {
		return err
	}
	if dir := path.Dir(key); dir != "." && dir != "" {
		if err := s.mkdirAll(dir); err != nil {
			return err
		}
	}

	tmpKey := path.Join(path.Dir(key), ".obj-"+randomSuffix()+".tmp")
	tmp, err := s.root.OpenFile(tmpKey, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		_ = s.root.Remove(tmpKey)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = s.root.Remove(tmpKey)
		return err
	}
	if err := s.root.Rename(tmpKey, key); err != nil {
		_ = s.root.Remove(tmpKey)
		return err
	}
	return nil
}

func (s *LocalStore) mkdirAll(relDir string) error {
	parts := strings.Split(relDir, "/")
	cur := ""
	for _, p := range parts {
		if cur == "" {
			cur = p
		} else {
			cur = cur + "/" + p
		}
		if err := s.root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

func (s *LocalStore) ObjectMeta(_ context.Context, key string) (ObjectMeta, error) {
	if err := ValidateKey(key); err != nil {
		return ObjectMeta{}, err
	}
	fi, err := s.root.Stat(key)
	if errors.Is(err, os.ErrNotExist) {
		return ObjectMeta{}, ErrNotFound
	}
	if err != nil {
		return ObjectMeta{}, err
	}
	if fi.IsDir() {
		return ObjectMeta{}, ErrNotFound
	}
	return localMeta(key, fi), nil
}

func (s *LocalStore) OpenObject(_ context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error) {
	if err := ValidateKey(key); err != nil {
		return nil, ObjectMeta{}, err
	}
	f, err := s.root.Open(key)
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
	if fi.IsDir() {
		f.Close()
		return nil, ObjectMeta{}, ErrNotFound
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
	if err := ValidateKey(key); err != nil {
		return err
	}
	err := s.root.Remove(key)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *LocalStore) ListPrefix(_ context.Context, prefix string) ([]string, error) {
	var keys []string
	err := fs.WalkDir(s.root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		key := path.Clean(p)
		if strings.HasPrefix(key, prefix) && !strings.HasPrefix(path.Base(key), ".") {
			keys = append(keys, key)
		}
		return nil
	})
	return keys, err
}

func (s *LocalStore) Close() error {
	if s.root != nil {
		return s.root.Close()
	}
	return nil
}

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

func randomSuffix() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}
