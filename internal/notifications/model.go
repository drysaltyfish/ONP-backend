// Package notifications owns the per-user notification inbox: the mention
// notifications a comment produces, the list the recipient reads and the read
// flag. M2 stops at delivery and reading; subscriptions, webhooks and digests
// are M4 (F-CLB-006).
//
// A notification is not a second visibility rule. The comment slice decides who
// may be notified by asking the record read seam, so a notification only ever
// exists for a user that could already open the record. A notification is also
// outside the collaboration sequence: it never changes a record version and
// never writes an operation.
//
// See .scratch/m2-presentation/issues/13-mentions-notifications.md and spec.md
// §D3.3.
package notifications

import "time"

// Kinds and resource types of M2. The kind is the notification centre enum;
// M2 only produces mention notifications.
const (
	KindMention     = "mention"
	ResourceComment = "comment"
)

// Notification is one row of the recipient's inbox.
type Notification struct {
	ID           string         `json:"id"`
	Kind         string         `json:"kind"`
	ActorID      string         `json:"actor_id"`
	ResourceType string         `json:"resource_type"`
	ResourceID   string         `json:"resource_id"`
	Payload      map[string]any `json:"payload"`
	ReadAt       *time.Time     `json:"read_at,omitempty"`
	// ResourceDeleted marks a notification whose target is gone (a deleted
	// comment): the notification stays readable as history, but the client must
	// not offer to open the resource.
	ResourceDeleted bool      `json:"resource_deleted"`
	CreatedAt       time.Time `json:"created_at"`

	TenantID string `json:"-"`
	UserID   string `json:"-"`
}

// Mention is one resolved mention the comment slice delivers: the recipient who
// may read the record and the comment that names them. It is the delivery seam,
// called inside the comment transaction so a notification and its comment
// commit together.
type Mention struct {
	TenantID  string
	UserID    string
	ActorID   string
	CommentID string
	RecordID  string
	TableID   string
	AppID     string
}

// PageParams is one page request of the notification list.
type PageParams struct {
	Limit  int
	Offset int
}

// ReadInput is the request body of POST /notifications:read.
type ReadInput struct {
	IDs []string `json:"ids"`
}
