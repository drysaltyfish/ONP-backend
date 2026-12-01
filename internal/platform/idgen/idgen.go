package idgen

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"sync"

	"github.com/oklog/ulid/v2"
)

// Generator produces globally unique resource IDs.
type Generator interface {
	New() string
}

// Or returns g, or a ULID generator when g is nil.
func Or(g Generator) Generator {
	if g == nil {
		return NewULID()
	}
	return g
}

type ULID struct {
	mu      sync.Mutex
	entropy *ulid.MonotonicEntropy
}

func NewULID() *ULID {
	return &ULID{entropy: ulid.Monotonic(rand.Reader, 0)}
}

func (g *ULID) New() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return ulid.MustNew(ulid.Now(), g.entropy).String()
}

// Valid reports whether value has the shape of a stored identifier: 26
// characters of Crockford base32 that parse as a ULID. The generator owns the
// format, so this is the single place that answers "is this an id"; every
// entry point that receives an id from outside (a field property, a filter
// value) calls it instead of copying the alphabet.
//
// It is a shape check, not an existence check: a well-formed id of nothing is
// still valid here, and the caller's database lookup is what decides whether
// the resource exists.
func Valid(value string) bool {
	if len(value) != 26 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= '0' && c <= '9' {
			continue
		}
		// Crockford base32: I, L, O and U are not part of the alphabet.
		if c >= 'A' && c <= 'Z' && c != 'I' && c != 'L' && c != 'O' && c != 'U' {
			continue
		}
		return false
	}
	_, err := ulid.Parse(value)
	return err == nil
}

// fixedFallbackPrefix is the ULID-shaped prefix of the synthesised IDs: four
// Crockford characters, so a fallback id has the 26 characters every id this
// package mints has.
const fixedFallbackPrefix = "01HX"

// Fixed returns IDs from a sequence. The seeded ids are returned in order and
// the remaining ones are synthesised from a stable prefix and a strictly
// increasing call counter, so tests stay readable without two objects ever
// sharing an id.
type Fixed struct {
	mu   sync.Mutex
	next int
	ids  []string
}

func NewFixed(ids ...string) *Fixed { return &Fixed{ids: ids} }

func (f *Fixed) New() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.next < len(f.ids) {
		id := f.ids[f.next]
		f.next++
		return id
	}
	// The counter is never taken modulo anything: %022d pads the strictly
	// increasing call number to the 22 characters a ULID has after its
	// 4-character prefix. A modulo would repeat the last ten fallbacks, which
	// is what a test that seeds one id and mints a dozen objects did.
	f.next++
	return fmt.Sprintf("%s%022d", fixedFallbackPrefix, f.next)
}

// RandomToken returns a URL-safe random token.
func RandomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
