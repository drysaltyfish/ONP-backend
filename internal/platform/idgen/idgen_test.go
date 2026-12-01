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
