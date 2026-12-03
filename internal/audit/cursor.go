package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

// Cursor resources pin a token to the list that minted it. The audit log and
// the alert stream are separate queries over separate tables, so a genuine
// token of one must never page the other.
const (
	cursorResourceAudit  = "audit"
	cursorResourceAlerts = "alerts"
)

// auditCursor is the signed position of an audit or alert list: the ordering
// tuple of the last returned row, bound to the list and the filter that
// produced it. The list is ordered by timestamp and then by id, so the pair
// identifies one place in the log.
type auditCursor struct {
	At       time.Time `json:"at"`
	ID       string    `json:"id"`
	Resource string    `json:"resource"`
	Filter   string    `json:"filter"`
}

// cursorFilter is the list filter a cursor is bound to. Both list filters
// expose their WHERE inputs, so a token cannot be replayed against another
// query even when its signature is genuine.
type cursorFilter interface {
	cursorFingerprint() string
}

// Filter implements cursorFilter over the audit WHERE inputs.
func (f Filter) cursorFingerprint() string {
	return filterFingerprint(f.TenantID, f.ActorID, f.ResourceType, f.Action,
		cursorTime(f.From), cursorTime(f.To))
}

// AlertFilter implements cursorFilter over the alert WHERE inputs. The
// acknowledgement filter is tri-state: unset, only acknowledged, only open.
func (f AlertFilter) cursorFingerprint() string {
	acknowledged := "any"
	if f.Acknowledged != nil {
		acknowledged = fmt.Sprint(*f.Acknowledged)
	}
	return filterFingerprint(f.TenantID, f.Level, f.Source, acknowledged,
		cursorTime(f.From), cursorTime(f.To))
}

// cursorTime renders a time-window bound canonically: UTC RFC 3339 nano, and
// the empty string for the open end of a window, so the same instant in
// another zone or at another precision still fingerprints alike.
func cursorTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// filterFingerprint hashes the WHERE inputs of one list filter. Each part is
// length-prefixed so two different filters cannot serialize to the same
// preimage.
func filterFingerprint(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(h, "%d:%s", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// encodeAuditCursor signs one position through the shared pagination codec, so
// a client cannot rewrite its place in the log. The token also carries the
// list and filter it was minted for, so a genuine token replayed elsewhere is
// refused instead of silently skipping or repeating rows.
func encodeAuditCursor(codec pagination.Codec, resource string, filter cursorFilter, at time.Time, id string) (string, error) {
	return codec.Encode(auditCursor{
		At: at.UTC(), ID: id, Resource: resource, Filter: filter.cursorFingerprint(),
	})
}

// decodeAuditCursor verifies and reads one signed position. An empty token is
// the first page; anything unreadable is the client mistake the shared codec
// reports. A token minted for another list or filter is the same 422 with the
// historical cursor field shape, never a quiet page of unrelated rows.
func decodeAuditCursor(codec pagination.Codec, resource string, filter cursorFilter, token string) (time.Time, string, error) {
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
	if position.Resource != resource || position.Filter != filter.cursorFingerprint() {
		return time.Time{}, "", errs.Fields("invalid cursor",
			[]map[string]any{errs.FieldError("cursor", "cursor does not belong to this list")})
	}
	return position.At.UTC(), position.ID, nil
}
