package identity

import (
	"fmt"
	"strings"
	"testing"
)

// TestNewRejectsNilSigner pins the construction-time contract of the signer.
// clock and idgen have an Or helper because a usable fallback exists; a signing
// key has none, so New must fail while the graph is assembled instead of
// storing a nil dependency that the authenticator dereferences per request.
func TestNewRejectsNilSigner(t *testing.T) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			t.Fatal("New accepted a nil Signer: the missing dependency would surface as a 500 on the first authenticated request")
		}
		if msg := fmt.Sprint(recovered); !strings.Contains(msg, "Signer") {
			t.Fatalf("panic %q does not name the missing dependency", msg)
		}
	}()
	New(Deps{})
}
