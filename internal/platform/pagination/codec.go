package pagination

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// CursorVersion is the wire-format marker of every opaque cursor. A token from
// any other version is a validation failure, never an internal error.
const CursorVersion = "v1"

// Codec signs and verifies opaque cursors. It is the only place in the tree
// that knows the token layout or touches an HMAC, so a resource cannot invent
// its own unsigned encoding: an unsigned cursor lets a client forge its
// position in the list.
//
// Wire format: v1.<base64url(payload)>.<base64url(hmac-sha256(secret, "v1."+body))>.
// The prefix is part of the signed text, so the version cannot be downgraded.
type Codec struct {
	secret []byte
}

// NewCodec builds a codec for the deployment cursor secret. The key is copied:
// a caller mutating its buffer later does not change which tokens verify.
func NewCodec(secret []byte) Codec {
	return Codec{secret: append([]byte(nil), secret...)}
}

// Encode renders the signed token of one payload. The payload is JSON encoded
// here, so a resource cannot sign bytes it did not encode, and every marshal
// failure lands in one place as an internal error.
func (c Codec) Encode(payload any) (string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", errs.Internal(err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(body)
	signed := CursorVersion + "." + encoded
	return signed + "." + base64.RawURLEncoding.EncodeToString(c.sign(signed)), nil
}

// Decode verifies the signature and returns the payload of a token. Every
// failure is a 422 validation failure on the cursor parameter: an unreadable
// token is a client mistake, not an internal error.
func (c Codec) Decode(token string) ([]byte, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != CursorVersion {
		return nil, errInvalidCursor("cursor is malformed")
	}
	actual, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(c.sign(parts[0]+"."+parts[1]), actual) {
		return nil, errInvalidCursor("cursor signature does not match")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errInvalidCursor("cursor payload is not base64url")
	}
	return payload, nil
}

func (c Codec) sign(text string) []byte {
	mac := hmac.New(sha256.New, c.secret)
	_, _ = mac.Write([]byte(text))
	return mac.Sum(nil)
}

// errInvalidCursor keeps the historical details shape so clients that read the
// offending field out of a validation failure still find "cursor".
func errInvalidCursor(reason string) *errs.Error {
	e := errs.Invalid(reason)
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError("cursor", reason)}}
	return e
}
