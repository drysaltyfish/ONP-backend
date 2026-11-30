package audit

import (
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// Defaults for the audit slice.
const (
	DefaultRetentionDays  = 180
	DefaultPurgeBatch     = 1000
	DefaultExportMaxRows  = 100000
	DefaultExportMaxBytes = 64 << 20
	DefaultAlertQueue     = 1024
	DefaultAlertBatch     = 200
	// AlertWindow is the aggregation bucket for identical alerts.
	AlertWindow     = 5 * time.Minute
	maxPurgeBatches = 10000
)

// RetentionProvider reports the configured audit retention in days. Ticket
// 04 supplies the tenant-aware implementation; the default is 180 days.
type RetentionProvider interface {
	AuditRetentionDays() int
}

// StaticRetention is a fixed retention provider for composition and tests.
type StaticRetention int

func (s StaticRetention) AuditRetentionDays() int { return int(s) }

// Entry is one audit row as returned by the query API.
type Entry struct {
	ID           string          `json:"id"`
	TenantID     string          `json:"tenant_id"`
	ActorID      string          `json:"actor_id"`
	Action       string          `json:"action"`
	ResourceType string          `json:"resource_type"`
	ResourceID   string          `json:"resource_id"`
	Before       json.RawMessage `json:"before"`
	After        json.RawMessage `json:"after"`
	RequestID    string          `json:"request_id"`
	At           time.Time       `json:"at"`
}

// Filter selects audit rows. An empty TenantID means every tenant and is
// only reachable for platform administrators.
type Filter struct {
	TenantID     string
	ActorID      string
	ResourceType string
	Action       string
	From         time.Time
	To           time.Time
}

// PageParams carries offset- or cursor-based paging. A non-nil Offset
// selects total counting; a non-empty cursor selects keyset paging.
type PageParams struct {
	Limit  int
	Offset *int
	Cursor string
}

// Page is one page of audit rows.
type Page struct {
	Items      []Entry `json:"items"`
	Total      *int    `json:"total,omitempty"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

// CleanupResult reports one retention run.
type CleanupResult struct {
	Deleted       int
	Batches       int
	RetentionDays int
}

// AlertFilter selects alerts; an empty TenantID means every tenant.
type AlertFilter struct {
	TenantID     string
	Level        string
	Source       string
	Acknowledged *bool
	From         time.Time
	To           time.Time
}

// AlertEntry is one aggregated alert.
type AlertEntry struct {
	ID             string          `json:"id"`
	TenantID       string          `json:"tenant_id"`
	Level          string          `json:"level"`
	Source         string          `json:"source"`
	Summary        string          `json:"summary"`
	Context        json.RawMessage `json:"context"`
	Count          int             `json:"count"`
	FirstSeenAt    time.Time       `json:"first_seen_at"`
	LastSeenAt     time.Time       `json:"last_seen_at"`
	CreatedAt      time.Time       `json:"created_at"`
	Acknowledged   bool            `json:"acknowledged"`
	AcknowledgedAt *time.Time      `json:"acknowledged_at,omitempty"`
	AcknowledgedBy string          `json:"acknowledged_by,omitempty"`
}

// AlertPage is one page of alerts.
type AlertPage struct {
	Items      []AlertEntry `json:"items"`
	Total      *int         `json:"total,omitempty"`
	NextCursor string       `json:"next_cursor,omitempty"`
}

// AckActor is the administrator acknowledging an alert.
type AckActor struct {
	UserID   string
	TenantID string
	Platform bool
}

type cursorPayload struct {
	At time.Time `json:"at"`
	ID string    `json:"id"`
}

func encodeCursor(at time.Time, id string) string {
	raw, err := json.Marshal(cursorPayload{At: at.UTC(), ID: id})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(value string) (time.Time, string, error) {
	if value == "" {
		return time.Time{}, "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return time.Time{}, "", errs.Invalid("invalid cursor")
	}
	var payload cursorPayload
	if err := json.Unmarshal(raw, &payload); err != nil || payload.ID == "" || payload.At.IsZero() {
		return time.Time{}, "", errs.Invalid("invalid cursor")
	}
	return payload.At.UTC(), payload.ID, nil
}
