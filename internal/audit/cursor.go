package audit

import (
	"encoding/json"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

// auditCursor is the signed position of an audit or alert list: the ordering
// tuple of the last returned row. The list is ordered by timestamp and then by
// id, so the pair identifies one place in the log.
type auditCursor struct {
	At time.Time `json:"at"`
	ID string    `json:"id"`
}

// encodeAuditCursor signs one position through the shared pagination codec, so
// a client cannot rewrite its place in the log. The old base64 cursor had no
// signature and let a caller skip or repeat arbitrary rows.
func encodeAuditCursor(codec pagination.Codec, at time.Time, id string) (string, error) {
	body, err := json.Marshal(auditCursor{At: at.UTC(), ID: id})
	if err != nil {
		return "", errs.Internal(err)
	}
	token, err := codec.Encode(body)
	if err != nil {
		return "", errs.Internal(err)
	}
	return token, nil
}

// decodeAuditCursor verifies and reads one signed position. An empty token is
// the first page; anything unreadable is the client mistake the shared codec
// reports.
func decodeAuditCursor(codec pagination.Codec, token string) (time.Time, string, error) {
	if token == "" {
		return time.Time{}, "", nil
	}
	body, err := codec.Decode(token)
	if err != nil {
		return time.Time{}, "", err
	}
	var position auditCursor
	if err := json.Unmarshal(body, &position); err != nil || position.ID == "" || position.At.IsZero() {
		return time.Time{}, "", errs.Invalid("invalid cursor")
	}
	return position.At.UTC(), position.ID, nil
}
