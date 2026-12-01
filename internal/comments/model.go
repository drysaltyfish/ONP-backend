// Package comments owns record and cell comments: the thread model (one level
// of replies), the resolve flag, the soft delete and the per-record cap.
//
// A comment is outside the collaboration sequence: it never changes the record
// version, never writes an operation and never advances the table sequence, so
// a discussion cannot make a client resync its data. Reading and writing a
// comment goes through the record read seam (records.GetRecord), which is what
// applies the row predicate: a comment endpoint never invents a second
// visibility rule.
//
// See .scratch/m2-presentation/issues/07-comments.md and spec.md §D3.1/D3.2.
package comments

import "time"

// MaxBodyLength is the upper bound of one comment body, in characters.
const MaxBodyLength = 10000

// MaxPerRecord is the number of active comments one record may hold.
const MaxPerRecord = 1000

// Comment is one record or cell comment. A top-level comment carries no
// parent and no root; a reply carries the thread root in RootID and the
// comment it answered in ParentID.
type Comment struct {
	ID         string     `json:"id"`
	RecordID   string     `json:"record_id"`
	FieldID    *string    `json:"field_id,omitempty"`
	ParentID   *string    `json:"parent_id,omitempty"`
	RootID     *string    `json:"root_id,omitempty"`
	AuthorID   string     `json:"author_id"`
	Body       string     `json:"body"`
	Mentions   []string   `json:"mentions"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	ResolvedBy *string    `json:"resolved_by,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`

	TenantID  string     `json:"-"`
	AppID     string     `json:"-"`
	TableID   string     `json:"-"`
	DeletedAt *time.Time `json:"-"`
}

// CreateInput is the request body of POST /records/{record_id}/comments.
type CreateInput struct {
	Body     string   `json:"body"`
	FieldID  *string  `json:"field_id"`
	ParentID *string  `json:"parent_id"`
	Mentions []string `json:"mentions"`
}

// Patch is the request body of PATCH /comments/{comment_id}: the members that
// are present are applied, an absent one leaves the stored value untouched.
type Patch struct {
	Body     *string `json:"body"`
	Resolved *bool   `json:"resolved"`
}

// PageParams is one page request of the comment list.
type PageParams struct {
	Limit  int
	Offset int
}
