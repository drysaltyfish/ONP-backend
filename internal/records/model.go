// Package records owns the single server-authoritative write path of data
// records: field validation and normalization, unique values, row-level write
// scope, the record version, the table sequence, the per-cell operations log
// and the audit entry. Every write (REST and collaboration) goes through
// ApplyCell/CreateRecord/UpdateRecord so no second SQL write path exists.
//
// See .scratch/m1-core/issues/07-record-write-path.md and spec.md §5.
package records

import (
	"context"
	"time"
)

// Record is one row of a data table. Data maps field IDs to normalized values;
// numbers are JSON strings so no precision is lost in transport or storage.
type Record struct {
	ID        string         `json:"id"`
	TableID   string         `json:"table_id"`
	Data      map[string]any `json:"data"`
	Version   int64          `json:"version"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
	DeletedAt *time.Time     `json:"deleted_at"`
	// FieldsOmitted lists the field IDs the caller may not read. Ticket 08
	// completes the read-side trimming contract; the write responses already
	// honour it so a writer never sees a field it cannot read.
	FieldsOmitted []string `json:"fields_omitted,omitempty"`
	// CanWrite reports whether the caller may update this row as it currently
	// stands: it holds record:update and the row is inside the merged row
	// predicate. It is always serialized, so false means "read-only" and never
	// "not computed". An update that moves a predicate field can still be
	// refused; the next read publishes the new answer (ADR-0017).
	CanWrite bool `json:"can_write"`
	// FieldsWritable lists the field IDs the caller may submit, sorted. It is
	// the set the write path accepts, so a server-assigned field never appears.
	// It is always serialized as an array, empty when no field is writable.
	FieldsWritable []string `json:"fields_writable"`

	TenantID  string  `json:"-"`
	CreatedBy *string `json:"-"`
	UpdatedBy *string `json:"-"`
}

// RecordWrite is the request body of a record create or update. An absent
// member of Data leaves the field untouched on update; an explicit null clears
// it. Version is required on update and ignored on create.
type RecordWrite struct {
	Data    map[string]any `json:"data"`
	Version *int64         `json:"version"`
}

// RecordUpdateItem is one entry of a batch update: the record id plus the same
// body as a single update.
type RecordUpdateItem struct {
	ID      string         `json:"id"`
	Data    map[string]any `json:"data"`
	Version *int64         `json:"version"`
}

// BatchCreateInput is the request body of records:batchCreate.
type BatchCreateInput struct {
	Records []RecordWrite `json:"records"`
}

// BatchUpdateInput is the request body of records:batchUpdate.
type BatchUpdateInput struct {
	Records []RecordUpdateItem `json:"records"`
}

// BatchDeleteInput is the request body of records:batchDelete.
type BatchDeleteInput struct {
	IDs []string `json:"ids"`
}

// BatchResult is the success envelope of every batch endpoint. A failed batch
// returns a typed error instead, so a committed batch always lists every item.
type BatchResult struct {
	Succeeded bool              `json:"succeeded"`
	Applied   int               `json:"applied"`
	Results   []BatchResultItem `json:"results"`
}

// BatchResultItem is one per-record outcome of a committed batch.
type BatchResultItem struct {
	Index  int     `json:"index"`
	Status string  `json:"status"`
	Record *Record `json:"record,omitempty"`
}

// Batch item statuses.
const (
	StatusOK    = "ok"
	StatusError = "error"
)

// ValidateResult is the response of records:validate. A dry run never persists
// anything, so it always answers 200 and reports validity in the body.
//
// Warnings are not validation results: they say what the dry run could not
// evaluate, so a client can tell "acceptable" from "acceptable and fully
// checked". The list is always present and empty for a table the dry run can
// answer completely (docs/records.md, 干跑与真写的差异).
type ValidateResult struct {
	Valid    bool             `json:"valid"`
	Errors   []map[string]any `json:"errors"`
	Warnings []map[string]any `json:"warnings"`
}

// Operation kinds of the operations log.
const (
	OpCellWrite      = "cell_write"
	OpRecordDeleted  = "record_deleted"
	OpRecordRestored = "record_restored"
)

// Broadcast states of an operation. A committed write is always inserted as
// pending; the post-commit broadcast moves it to broadcast or failed. A bulk
// write (import, table-level restore) inserts its operations as suppressed and
// publishes one summary frame instead of replaying them.
const (
	BroadcastPending    = "pending"
	BroadcastBroadcast  = "broadcast"
	BroadcastFailed     = "failed"
	BroadcastSuppressed = "suppressed"
)

// Operation is one row of the operations log: the unit of collaboration replay
// and of the "did every committed write reach the subscribers" check.
type Operation struct {
	TenantID      string
	TableID       string
	Seq           int64
	RecordID      string
	FieldID       string
	ActorID       string
	BaseVersion   int64
	ResultVersion int64
	Kind          string
	Before        any
	After         any
	RequestID     string
	ClientOpID    string
	Broadcast     string
	At            time.Time
	// Overwritten marks a last-write-wins cell write that replaced a value
	// written after the client's base version. It is not stored.
	Overwritten bool
}

// Event is the in-process broadcast payload ticket 10 delivers to the
// subscribers of a table. Ticket 07 defines the shape; ticket 10 owns the
// transport.
type Event struct {
	TableID     string    `json:"table_id"`
	Seq         int64     `json:"seq"`
	Kind        string    `json:"kind"`
	RecordID    string    `json:"record_id"`
	FieldID     string    `json:"field_id,omitempty"`
	Value       any       `json:"value,omitempty"`
	Before      any       `json:"before,omitempty"`
	Version     int64     `json:"version"`
	ActorID     string    `json:"actor_id"`
	ClientOpID  string    `json:"client_op_id,omitempty"`
	Overwritten bool      `json:"overwritten,omitempty"`
	At          time.Time `json:"at"`
}

// BroadcastHints are the facts about a committed write that the event cannot
// carry, so the publisher can render the frame the protocol promises: the
// arbitration report of a text merge and the character-level update of a text
// cell write.
//
// They are an explicit argument of Publisher instead of values stored in the
// write context: "what does this broadcast carry" is part of the interface,
// and a caller that forgets a fact fails to compile instead of silently
// downgrading a merge to a whole-cell overwrite.
type BroadcastHints struct {
	// MergeReport is the text-arbitration report the initiator must receive.
	// records never inspects it: only the publisher that produced it does.
	MergeReport any
	// TextUpdate is the character-level update of a text cell write. It belongs
	// to TextRecordID/TextFieldID only; the publisher attaches it to that cell's
	// frame and reports an update it cannot place.
	TextUpdate   []byte
	TextFieldID  string
	TextRecordID string
}

// Publisher delivers the committed operations to the collaboration centre.
// It is called after the transaction commits: a failure marks the operations
// failed and alerts, but never rolls the write back.
type Publisher interface {
	Publish(ctx context.Context, events []Event, hints BroadcastHints) error
}

// NopPublisher is the default publisher until ticket 10 lands.
type NopPublisher struct{}

// Publish implements Publisher.
func (NopPublisher) Publish(context.Context, []Event, BroadcastHints) error { return nil }

// CellMode selects how ApplyCell arbitrates a version mismatch.
type CellMode string

const (
	// CellStrict rejects a write whose base version is not the current one;
	// the REST update path uses it so a stale client never overwrites.
	CellStrict CellMode = "strict"
	// CellLWW writes when the record exists and reports the overwritten value;
	// the collaboration channel uses it (ADR-0002 last-write-wins).
	CellLWW CellMode = "lww"
)

// ApplyCellRequest is one cell write. ActorID defaults to the request user.
type ApplyCellRequest struct {
	TableID     string
	RecordID    string
	FieldID     string
	BaseVersion int64
	Value       any
	ActorID     string
	ClientOpID  string
	Mode        CellMode
	// Broadcast carries the facts the publisher needs and the event cannot hold
	// (the merge report and the character update of a text write).
	Broadcast BroadcastHints
}

// ApplyCellResult reports the applied cell write, including the value it
// overwrote so the collaboration channel can tell the initiator.
type ApplyCellResult struct {
	TableID       string
	RecordID      string
	FieldID       string
	Value         any
	PreviousValue any
	Overwritten   bool
	BaseVersion   int64
	Version       int64
	Seq           int64
}

// FieldValue is the value of one field at one record version.
type FieldValue struct {
	RecordID string
	FieldID  string
	Version  int64
	Value    any
	// Found is false when the history needed to answer the question is not
	// retained; ticket 10 then degrades to last-write-wins instead of inventing
	// an empty baseline.
	Found bool
}

// RestoreWindow is how long a soft-deleted record can be restored.
const RestoreWindow = 30 * 24 * time.Hour
