package query

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// cursorVersion is the wire-format marker of the opaque cursor. A token from
// any other version is a validation failure, never an internal error.
const cursorVersion = "v1"

// cursorPayload is the signed body of a cursor: the table it belongs to, the
// table sequence observed when the page was read, the sort signature, the sort
// tuple of the last returned row and that row ID.
//
// The sequence is carried for callers that correlate a page with a table state
// (ticket 10); a cursor is not a snapshot, so pagination never enforces it.
type cursorPayload struct {
	Version string    `json:"v"`
	TableID string    `json:"t"`
	Seq     int64     `json:"s"`
	Sort    []string  `json:"o"`
	Keys    []*string `json:"k"`
	ID      string    `json:"i"`
}

// encodeCursor renders the signed token: v1.<base64url(payload)>.<base64url(hmac)>.
func encodeCursor(secret []byte, payload cursorPayload) (string, error) {
	payload.Version = cursorVersion
	body, err := json.Marshal(payload)
	if err != nil {
		return "", errs.Internal(err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(body)
	signed := cursorVersion + "." + encoded
	return signed + "." + base64.RawURLEncoding.EncodeToString(signCursor(secret, signed)), nil
}

// decodeCursor verifies the signature and the table/sort binding of a token.
func decodeCursor(secret []byte, token, tableID string, sort []string) (cursorPayload, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != cursorVersion {
		return cursorPayload{}, errInvalidCursor("cursor is malformed")
	}
	expected := signCursor(secret, parts[0]+"."+parts[1])
	actual, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(expected, actual) {
		return cursorPayload{}, errInvalidCursor("cursor signature does not match")
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return cursorPayload{}, errInvalidCursor("cursor payload is not base64url")
	}
	var payload cursorPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return cursorPayload{}, errInvalidCursor("cursor payload is not valid JSON")
	}
	if payload.Version != cursorVersion || payload.TableID == "" || payload.ID == "" {
		return cursorPayload{}, errInvalidCursor("cursor version or identity is invalid")
	}
	if payload.TableID != tableID {
		return cursorPayload{}, errInvalidCursor("cursor belongs to another table")
	}
	if !sameStrings(payload.Sort, sort) {
		return cursorPayload{}, errInvalidCursor("cursor was issued for a different sort")
	}
	if len(payload.Keys) != len(sort) {
		return cursorPayload{}, errInvalidCursor("cursor sort tuple is incomplete")
	}
	return payload, nil
}

func signCursor(secret []byte, text string) []byte {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(text))
	return mac.Sum(nil)
}

func errInvalidCursor(reason string) *errs.Error {
	e := errs.Invalid(reason)
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError("cursor", reason)}}
	return e
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
