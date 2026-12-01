package query

import (
	"encoding/json"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

// cursorVersion is the payload schema version. It is the wire version of the
// shared codec: a token of another version is a validation failure, never an
// internal error.
const cursorVersion = pagination.CursorVersion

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

// encodeCursor renders the signed token through the shared codec: the payload
// is this package's, the wire format belongs to pagination.
func encodeCursor(secret []byte, payload cursorPayload) (string, error) {
	payload.Version = cursorVersion
	body, err := json.Marshal(payload)
	if err != nil {
		return "", errs.Internal(err)
	}
	token, err := pagination.NewCodec(secret).Encode(body)
	if err != nil {
		return "", errs.Internal(err)
	}
	return token, nil
}

// decodeCursor verifies the signature and the table/sort binding of a token.
func decodeCursor(secret []byte, token, tableID string, sort []string) (cursorPayload, error) {
	body, err := pagination.NewCodec(secret).Decode(token)
	if err != nil {
		return cursorPayload{}, err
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
