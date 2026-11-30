package query

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

func testSecret() []byte { return []byte("0123456789abcdef0123456789abcdef") }

func ptr(value string) *string { return &value }

func mustCursor(t *testing.T, payload cursorPayload) string {
	t.Helper()
	token, err := encodeCursor(testSecret(), payload)
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	return token
}

// TestCursorRoundTrip pins the opaque token contract: a valid token decodes
// back to the table, sequence, sort tuple and record id it was built from.
func TestCursorRoundTrip(t *testing.T) {
	payload := cursorPayload{
		TableID: "01HX0000000000000000000001",
		Seq:     42,
		Sort:    []string{"created_at:asc", "id:asc"},
		Keys:    []*string{ptr("2025-05-01T09:00:00Z"), nil},
		ID:      "01HX0000000000000000000002",
	}
	token := mustCursor(t, payload)
	decoded, err := decodeCursor(testSecret(), token, payload.TableID, payload.Sort)
	if err != nil {
		t.Fatalf("decode cursor: %v", err)
	}
	if decoded.Seq != payload.Seq || decoded.ID != payload.ID {
		t.Fatalf("decoded = %+v", decoded)
	}
	if len(decoded.Keys) != 2 || decoded.Keys[0] == nil || *decoded.Keys[0] != *payload.Keys[0] || decoded.Keys[1] != nil {
		t.Fatalf("keys = %v", decoded.Keys)
	}
}

func TestCursorRejectsTampering(t *testing.T) {
	payload := cursorPayload{TableID: "t1", Seq: 1, Sort: []string{"created_at:asc", "id:asc"}, Keys: []*string{ptr("x"), ptr("r1")}, ID: "r1"}
	token := mustCursor(t, payload)
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token must carry three parts: %q", token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	flipped := []byte(string(raw))
	flipped[0] ^= 0x01
	forged := parts[0] + "." + base64.RawURLEncoding.EncodeToString(flipped) + "." + parts[2]
	assertInvalidCursor(t, forged, "t1", payload.Sort)
	// A token with the signature of another payload is rejected as well.
	other := mustCursor(t, cursorPayload{TableID: "t1", Seq: 1, Sort: payload.Sort, Keys: []*string{ptr("y"), ptr("r9")}, ID: "r9"})
	swapped := parts[0] + "." + parts[1] + "." + strings.Split(other, ".")[2]
	assertInvalidCursor(t, swapped, "t1", payload.Sort)
}

func TestCursorRejectsCrossTableAndForeignSort(t *testing.T) {
	payload := cursorPayload{TableID: "t1", Seq: 7, Sort: []string{"created_at:asc", "id:asc"}, Keys: []*string{ptr("x"), ptr("r1")}, ID: "r1"}
	token := mustCursor(t, payload)
	assertInvalidCursor(t, token, "t2", payload.Sort)
	assertInvalidCursor(t, token, "t1", []string{"number:desc", "id:asc"})
}

func TestCursorRejectsMalformedTokens(t *testing.T) {
	for _, token := range []string{"", "v1", "v1.payload", "v2." + base64.RawURLEncoding.EncodeToString([]byte("{}")) + ".sig", "not-base64.at.all"} {
		assertInvalidCursor(t, token, "t1", nil)
	}
	// A payload signed with another secret is not accepted either.
	other, err := encodeCursor([]byte("ffffffffffffffffffffffffffffffff"), cursorPayload{TableID: "t1", Sort: nil, ID: "r1"})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	assertInvalidCursor(t, other, "t1", nil)
}

func assertInvalidCursor(t *testing.T, token, tableID string, sort []string) {
	t.Helper()
	_, err := decodeCursor(testSecret(), token, tableID, sort)
	if err == nil {
		t.Fatalf("cursor %q must be rejected", token)
	}
	typed, ok := errs.As(err)
	if !ok || typed.Code != "validation.invalid" || typed.Status != 422 {
		t.Fatalf("cursor error = %v, want 422 validation.invalid", err)
	}
}
