package identity

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
)

// PasswordHasher hashes passwords with argon2id; parameters are encoded in the
// hash string so they can evolve without a migration.
type PasswordHasher struct {
	Time        uint32
	Memory      uint32
	Parallelism uint8
	KeyLen      uint32
	SaltLen     uint32

	once  sync.Once
	dummy string
}

// DefaultPasswordHasher returns the production argon2id parameters.
func DefaultPasswordHasher() *PasswordHasher {
	return &PasswordHasher{Time: 3, Memory: 64 * 1024, Parallelism: 2, KeyLen: 32, SaltLen: 16}
}

// FastPasswordHasher returns cheap parameters for tests. It must never be used
// in production.
func FastPasswordHasher() *PasswordHasher {
	return &PasswordHasher{Time: 1, Memory: 8 * 1024, Parallelism: 1, KeyLen: 32, SaltLen: 16}
}

// Hash derives an encoded argon2id hash.
func (h *PasswordHasher) Hash(password string) (string, error) {
	salt := make([]byte, h.SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, h.Time, h.Memory, h.Parallelism, h.KeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, h.Memory, h.Time, h.Parallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// Verify reports whether password matches the encoded hash.
func (h *PasswordHasher) Verify(encoded, password string) bool {
	params, salt, want, err := decodeHash(encoded)
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, params.time, params.memory, params.parallelism, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// DummyVerify spends the same work as Verify for a non-existent user so that
// response timing does not reveal account existence.
func (h *PasswordHasher) DummyVerify(password string) {
	h.once.Do(func() {
		salt := []byte("onp-dummy-salt-01")
		key := argon2.IDKey([]byte("onp-dummy-password"), salt, h.Time, h.Memory, h.Parallelism, h.KeyLen)
		h.dummy = fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
			argon2.Version, h.Memory, h.Time, h.Parallelism,
			base64.RawStdEncoding.EncodeToString(salt),
			base64.RawStdEncoding.EncodeToString(key))
	})
	h.Verify(h.dummy, password)
}

type hashParams struct {
	memory      uint32
	time        uint32
	parallelism uint8
}

func decodeHash(encoded string) (hashParams, []byte, []byte, error) {
	var p hashParams
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return p, nil, nil, errors.New("invalid argon2id hash")
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return p, nil, nil, errors.New("unsupported argon2 version")
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memory, &p.time, &p.parallelism); err != nil {
		return p, nil, nil, errors.New("invalid argon2id parameters")
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return p, nil, nil, err
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return p, nil, nil, err
	}
	return p, salt, key, nil
}
