package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	// OWASP-recommended Argon2id parameters tuned to stay well within Cloud Run 256Mi RAM.
	argonTime    uint32 = 3
	argonMemory  uint32 = 32 * 1024 // 32 MiB
	argonThreads uint8  = 1
	argonKeyLen  uint32 = 32
	argonSaltLen        = 16
)

// UsersFile is the JSON structure stored in Secret Manager (opds-users) or a local file.
type UsersFile struct {
	Version int                  `json:"version"`
	Users   map[string]UserEntry `json:"users"`
}

// UserEntry represents one friend account.
type UserEntry struct {
	Hash      string    `json:"hash"`
	CreatedAt time.Time `json:"created_at"`
}

// NewUsersFile returns an initialized UsersFile.
func NewUsersFile() *UsersFile {
	return &UsersFile{
		Version: 1,
		Users:   make(map[string]UserEntry),
	}
}

// ParseUsersJSON decodes a UsersFile JSON document.
func ParseUsersJSON(data []byte) (*UsersFile, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return NewUsersFile(), nil
	}
	var uf UsersFile
	if err := json.Unmarshal(data, &uf); err != nil {
		return nil, fmt.Errorf("parse users json: %w", err)
	}
	if uf.Users == nil {
		uf.Users = make(map[string]UserEntry)
	}
	if uf.Version == 0 {
		uf.Version = 1
	}
	return &uf, nil
}

// LoadUsersFile reads and parses a UsersFile from disk.
func LoadUsersFile(path string) (*UsersFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseUsersJSON(data)
}

// MarshalJSONIndent serializes UsersFile with stable formatting.
func (u *UsersFile) MarshalJSONIndent() ([]byte, error) {
	if u.Version == 0 {
		u.Version = 1
	}
	if u.Users == nil {
		u.Users = make(map[string]UserEntry)
	}
	b, err := json.MarshalIndent(u, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// HashPassword hashes a plaintext password with Argon2id and returns a PHC string.
func HashPassword(password string) (string, error) {
	if len(password) == 0 {
		return "", errors.New("password must not be empty")
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate salt: %w", err)
	}
	hash := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	b64Salt := base64.RawStdEncoding.EncodeToString(salt)
	b64Hash := base64.RawStdEncoding.EncodeToString(hash)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonTime, argonThreads, b64Salt, b64Hash), nil
}

// VerifyPassword verifies a plaintext password against an encoded Argon2id PHC hash.
func VerifyPassword(password, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, errors.New("unsupported password hash format")
	}

	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false, errors.New("incompatible argon2 version")
	}

	var memory, iterations uint32
	var parallelism uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &iterations, &parallelism); err != nil {
		return false, fmt.Errorf("parse argon2 params: %w", err)
	}
	if memory == 0 || iterations == 0 || parallelism == 0 || memory > 256*1024 {
		return false, errors.New("invalid argon2 parameters")
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, fmt.Errorf("decode salt: %w", err)
	}
	wantHash, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, fmt.Errorf("decode hash: %w", err)
	}

	gotHash := argon2.IDKey([]byte(password), salt, iterations, memory, parallelism, uint32(len(wantHash)))
	return subtle.ConstantTimeCompare(gotHash, wantHash) == 1, nil
}
