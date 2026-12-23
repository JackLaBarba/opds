package admin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/JackLaBarba/opds/internal/auth"
)

// UsersBackend abstracts reading and writing the hashed users.json document
// across Google Cloud Secret Manager and local files.
type UsersBackend interface {
	ReadUsers(ctx context.Context) (*auth.UsersFile, error)
	WriteUsers(ctx context.Context, uf *auth.UsersFile) error
	Close() error
}

// LocalUsersBackend stores hashed users in a local JSON file (for dev/tests).
type LocalUsersBackend struct {
	path string
}

func NewLocalUsersBackend(path string) *LocalUsersBackend {
	return &LocalUsersBackend{path: path}
}

func (b *LocalUsersBackend) ReadUsers(_ context.Context) (*auth.UsersFile, error) {
	uf, err := auth.LoadUsersFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return auth.NewUsersFile(), nil
	}
	return uf, err
}

func (b *LocalUsersBackend) WriteUsers(_ context.Context, uf *auth.UsersFile) error {
	dir := filepath.Dir(b.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := uf.MarshalJSONIndent()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".users-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, b.path); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

func (b *LocalUsersBackend) Close() error { return nil }

// SecretManagerUsersBackend manages the opds-users secret in Google Cloud Secret Manager.
// When updating users, it creates a new secret version and destroys older enabled versions
// so the active version count stays at 1 (within the Always Free tier).
type SecretManagerUsersBackend struct {
	client     *secretmanager.Client
	secretName string // projects/<project>/secrets/<secret>
}

func NewSecretManagerUsersBackend(ctx context.Context, projectID, secretID string) (*SecretManagerUsersBackend, error) {
	if projectID == "" {
		return nil, errors.New("GCP project ID is required for Secret Manager")
	}
	if secretID == "" {
		secretID = "opds-users"
	}
	client, err := secretmanager.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("create secretmanager client: %w", err)
	}
	return &SecretManagerUsersBackend{
		client:     client,
		secretName: fmt.Sprintf("projects/%s/secrets/%s", projectID, secretID),
	}, nil
}

func (b *SecretManagerUsersBackend) ReadUsers(ctx context.Context) (*auth.UsersFile, error) {
	resp, err := b.client.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: b.secretName + "/versions/latest",
	})
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return auth.NewUsersFile(), nil
		}
		return nil, fmt.Errorf("access secret %s: %w", b.secretName, err)
	}
	return auth.ParseUsersJSON(resp.GetPayload().GetData())
}

func (b *SecretManagerUsersBackend) WriteUsers(ctx context.Context, uf *auth.UsersFile) error {
	data, err := uf.MarshalJSONIndent()
	if err != nil {
		return err
	}
	added, err := b.client.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
		Parent: b.secretName,
		Payload: &secretmanagerpb.SecretPayload{
			Data: data,
		},
	})
	if err != nil {
		return fmt.Errorf("add secret version: %w", err)
	}

	// Destroy prior enabled versions so active version count stays at 1 (free tier)
	// and revoked hashes are cleaned up; surface any cleanup failure as a warning.
	it := b.client.ListSecretVersions(ctx, &secretmanagerpb.ListSecretVersionsRequest{
		Parent: b.secretName,
		Filter: "state:ENABLED",
	})
	for {
		v, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: list prior secret versions failed (old versions may remain active): %v\n", err)
			break
		}
		if v.GetName() == added.GetName() {
			continue
		}
		if _, err := b.client.DestroySecretVersion(ctx, &secretmanagerpb.DestroySecretVersionRequest{
			Name: v.GetName(),
		}); err != nil {
			fmt.Fprintf(os.Stderr, "warning: destroy old secret version %s failed: %v\n", v.GetName(), err)
		}
	}
	return nil
}

func (b *SecretManagerUsersBackend) Close() error {
	return b.client.Close()
}

// AddOrUpdateUser hashes password with Argon2id and stores it for username.
func AddOrUpdateUser(ctx context.Context, backend UsersBackend, username, password string) error {
	username = strings.TrimSpace(username)
	if err := auth.ValidateUsername(username); err != nil {
		return err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	uf, err := backend.ReadUsers(ctx)
	if err != nil {
		return err
	}
	uf.Users[username] = auth.UserEntry{
		Hash:      hash,
		CreatedAt: time.Now().UTC(),
	}
	return backend.WriteUsers(ctx, uf)
}

// RemoveUser removes a friend account from the user store.
func RemoveUser(ctx context.Context, backend UsersBackend, username string) error {
	username = strings.TrimSpace(username)
	uf, err := backend.ReadUsers(ctx)
	if err != nil {
		return err
	}
	if _, ok := uf.Users[username]; !ok {
		return fmt.Errorf("user %q not found", username)
	}
	delete(uf.Users, username)
	return backend.WriteUsers(ctx, uf)
}

// ListUsers returns sorted usernames with creation timestamps.
func ListUsers(ctx context.Context, backend UsersBackend) ([]struct {
	Username  string
	CreatedAt time.Time
}, error) {
	uf, err := backend.ReadUsers(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(uf.Users))
	for name := range uf.Users {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]struct {
		Username  string
		CreatedAt time.Time
	}, 0, len(names))
	for _, name := range names {
		out = append(out, struct {
			Username  string
			CreatedAt time.Time
		}{
			Username:  name,
			CreatedAt: uf.Users[name].CreatedAt,
		})
	}
	return out, nil
}
