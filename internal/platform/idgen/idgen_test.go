package idgen_test

import (
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/idgen"
)

const ulidAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func TestOrDefaultsToULID(t *testing.T) {
	g := idgen.Or(nil)
	if g == nil {
		t.Fatal("Or(nil) = nil")
	}
	id := g.New()
	if len(id) != 26 {
		t.Fatalf("New() = %q, want a 26-character ULID", id)
	}
	for _, r := range id {
		if !strings.ContainsRune(ulidAlphabet, r) {
			t.Fatalf("New() = %q, want ULID alphabet", id)
		}
	}
}

func TestOrKeepsProvidedGenerator(t *testing.T) {
	f := idgen.NewFixed("01HX0000000000000000000001")
	if got := idgen.Or(f); got != f {
		t.Fatalf("Or(g) = %v, want the provided instance", got)
	}
}

// TestValidAcceptsGeneratedIDs pins the shape check to the generator's own
// output: every id this package mints is an id by its own definition.
func TestValidAcceptsGeneratedIDs(t *testing.T) {
	generator := idgen.NewULID()
	for i := 0; i < 4; i++ {
		if id := generator.New(); !idgen.Valid(id) {
			t.Fatalf("Valid(%q) = false for a generated id", id)
		}
	}
	if !idgen.Valid("01ARZ3NDEKTSV4RRFFQ69G5FAV") {
		t.Fatal("Valid() rejected the canonical example id")
	}
}

// TestValidRejectsWhatIsNotAnID covers the two ways a string can fail: the
// Crockford alphabet and the 128-bit ULID range.
func TestValidRejectsWhatIsNotAnID(t *testing.T) {
	cases := map[string]string{
		"empty":              "",
		"too short":          "01ARZ3NDEKTSV4RRFFQ69G5FA",
		"too long":           "01ARZ3NDEKTSV4RRFFQ69G5FAVV",
		"excluded letter I":  "01IRZ3NDEKTSV4RRFFQ69G5FAV",
		"excluded letter U":  "01URZ3NDEKTSV4RRFFQ69G5FAV",
		"lowercase":          "01arz3ndektsv4rrffq69g5fav",
		"path separator":     "01ARZ3NDEKTSV4RRFFQ69G5F/V",
		"overflowing number": "ZZZZZZZZZZZZZZZZZZZZZZZZZZ",
	}
	for name, value := range cases {
		if idgen.Valid(value) {
			t.Fatalf("%s: Valid(%q) = true", name, value)
		}
	}
}

// TestFixedFallbackIDsAreUnique locks the fallback of the Fixed generator: a
// test that seeds fewer IDs than it mints must keep getting distinct IDs. The
// old fallback suffixed a decimal digit to a 25-character prefix, so the
// eleventh minted ID repeated an earlier one and two resources shared a
// primary key.
func TestFixedFallbackIDsAreUnique(t *testing.T) {
	f := idgen.NewFixed("01HX0000000000000000000001")
	seen := make(map[string]struct{}, 40)
	for i := 0; i < 40; i++ {
		id := f.New()
		if _, ok := seen[id]; ok {
			t.Fatalf("New() returned %q twice within %d calls", id, i+1)
		}
		seen[id] = struct{}{}
	}
	// A fallback id is a real id: the same shape check the rest of the service
	// applies to an id from outside must accept what this generator mints.
	for id := range seen {
		if !idgen.Valid(id) {
			t.Fatalf("Fixed minted %q, which idgen.Valid rejects", id)
		}
	}
}
