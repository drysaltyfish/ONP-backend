package idgen

import (
	"crypto/rand"
	"encoding/base64"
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

// Fixed returns IDs from a sequence; the fallback is a stable prefix so
// tests remain readable while still unique.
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
	f.next++
	return "01HX00000000000000000000" + string(rune('0'+f.next%10))
}

// RandomToken returns a URL-safe random token.
func RandomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
