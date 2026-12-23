package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	// MinPasswordLength enforces a minimum length for internet-exposed HTTP Basic Auth accounts.
	MinPasswordLength = 12
	// MaxPasswordLength bounds password length to prevent oversized Basic Auth inputs.
	MaxPasswordLength = 256

	// OWASP-recommended Argon2id parameters tuned to stay well within Cloud Run 256Mi RAM.
	argonTime    uint32 = 3
	argonMemory  uint32 = 32 * 1024 // 32 MiB
	argonThreads uint8  = 1
	argonKeyLen  uint32 = 32
	argonSaltLen        = 16

	minArgonMemory      uint32 = 1024
	maxArgonMemory      uint32 = 256 * 1024
	maxArgonIterations  uint32 = 20
	maxArgonParallelism uint8  = 4
	minArgonSaltLen            = 16
	minArgonHashLen            = 16
	maxArgonHashLen            = 64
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

// ValidateUsername checks that a username is safe for HTTP Basic Auth and logging.
func ValidateUsername(username string) error {
	if username == "" || len(username) > 128 {
		return errors.New("username must be 1 to 128 characters")
	}
	for i := 0; i < len(username); i++ {
		c := username[i]
		if c < 0x20 || c == 0x7f || c == ':' || c == ' ' || c == '\t' {
			return fmt.Errorf("invalid username %q (must not contain colons, spaces, or control characters)", username)
		}
	}
	return nil
}

// ValidatePassword checks password length bounds for HTTP Basic Auth accounts.
func ValidatePassword(password string) error {
	if len(password) < MinPasswordLength {
		return fmt.Errorf("password must be at least %d characters", MinPasswordLength)
	}
	if len(password) > MaxPasswordLength {
		return fmt.Errorf("password must be at most %d characters", MaxPasswordLength)
	}
	return nil
}

// GeneratePassword generates a high-entropy, easy-to-type random password using crypto/rand.
func GeneratePassword(length int) (string, error) {
	if length < MinPasswordLength {
		length = 20
	}
	// Unambiguous alphanumeric alphabet (excludes 0/O, 1/l/I).
	const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	maxIdx := big.NewInt(int64(len(alphabet)))
	out := make([]byte, length)
	for i := range out {
		n, err := rand.Int(rand.Reader, maxIdx)
		if err != nil {
			return "", fmt.Errorf("generate random password: %w", err)
		}
		out[i] = alphabet[n.Int64()]
	}
	return string(out), nil
}

// HashPassword hashes a plaintext password with Argon2id and returns a PHC string.
func HashPassword(password string) (string, error) {
	if err := ValidatePassword(password); err != nil {
		return "", err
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
	if len(password) == 0 || len(password) > MaxPasswordLength {
		return false, nil
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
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
	if memory < minArgonMemory || memory > maxArgonMemory ||
		iterations == 0 || iterations > maxArgonIterations ||
		parallelism == 0 || parallelism > maxArgonParallelism {
		return false, errors.New("invalid argon2 parameters")
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, fmt.Errorf("decode salt: %w", err)
	}
	if len(salt) < minArgonSaltLen {
		return false, errors.New("argon2 salt too short")
	}
	wantHash, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, fmt.Errorf("decode hash: %w", err)
	}
	if len(wantHash) < minArgonHashLen || len(wantHash) > maxArgonHashLen {
		return false, errors.New("invalid argon2 hash length")
	}

	gotHash := argon2.IDKey([]byte(password), salt, iterations, memory, parallelism, uint32(len(wantHash)))
	return subtle.ConstantTimeCompare(gotHash, wantHash) == 1, nil
}
