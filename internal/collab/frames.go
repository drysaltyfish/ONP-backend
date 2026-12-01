package collab

import (
	"encoding/json"
	"time"

	"github.com/bitnp/onp-backend/internal/records"
)

// Wire frames of docs/api/collab-protocol.md. Each frame is one JSON text
// message; the examples of the document are the samples the tests assert.

// helloFrame is the first frame after a successful handshake.
type helloFrame struct {
	Type            string `json:"type"`
	TableID         string `json:"table_id"`
	Seq             int64  `json:"seq"`
	SessionID       string `json:"session_id"`
	HeartbeatSecond int    `json:"heartbeat_seconds"`
	ResumeMaxOps    int64  `json:"resume_max_ops"`
}

// opFrame is one client cell-write intent.
//
// A text field may carry TextUpdate instead of Value: it is a Yjs V1 update, so
// the server merges it character by character against the document of that cell
// instead of replacing the value (spec D5.1). Both members may be present, which
// is what lets the server fall back to the paragraph merge when the document
// cannot integrate the update.
type opFrame struct {
	Type        string `json:"type"`
	ID          string `json:"id,omitempty"`
	RecordID    string `json:"record_id"`
	FieldID     string `json:"field_id"`
	BaseVersion *int64 `json:"base_version"`
	Value       any    `json:"value"`
	TextUpdate  []byte `json:"text_update,omitempty"`
}

// textStateFrame asks for what this peer is missing from one text document. An
// absent or empty state vector asks for the whole document.
type textStateFrame struct {
	Type        string `json:"type"`
	RecordID    string `json:"record_id"`
	FieldID     string `json:"field_id"`
	StateVector []byte `json:"state_vector,omitempty"`
}

// textSyncFrame is the answer to a textStateFrame: an incremental update
// (text_update) or the whole document (text_snapshot). Update is base64 in JSON;
// an empty update means the peer is already up to date.
type textSyncFrame struct {
	Type        string   `json:"type"`
	RecordID    string   `json:"record_id"`
	FieldID     string   `json:"field_id"`
	Update      []byte   `json:"update"`
	StateVector []byte   `json:"state_vector"`
	Seq         int64    `json:"seq"`
	Version     int64    `json:"version"`
	Warnings    []string `json:"warnings,omitempty"`
}

// resumeFrame asks for the operations committed after Since.
type resumeFrame struct {
	Type  string `json:"type"`
	Since *int64 `json:"since"`
}

// presenceFrame carries the transient presence state of a client.
type presenceFrame struct {
	Type  string `json:"type"`
	State string `json:"state"`
}

// cursorFrame carries one transient cursor position.
type cursorFrame struct {
	Type     string `json:"type"`
	RecordID string `json:"record_id"`
	FieldID  string `json:"field_id"`
	Offset   *int   `json:"offset"`
}

// mergeConflict is one paragraph both sides changed. The server value wins.
type mergeConflict struct {
	Paragraph int    `json:"paragraph"`
	Base      string `json:"base"`
	Client    string `json:"client"`
	Server    string `json:"server"`
}

// mergeReport describes a text merge (or its degradation to last-write-wins).
// Warnings is the human-readable form of DegradedReason; a degraded text write
// still succeeds, so this is how the client learns that the character history of
// the cell was rebuilt (spec D5.4).
type mergeReport struct {
	Conflicts      []mergeConflict `json:"conflicts"`
	ConflictCount  int             `json:"conflict_count"`
	Degraded       bool            `json:"degraded,omitempty"`
	DegradedReason string          `json:"degraded_reason,omitempty"`
	Warnings       []string        `json:"warnings,omitempty"`
}

// opAppliedFrame announces one committed cell write, to every subscriber
// including the initiator.
type opAppliedFrame struct {
	Type          string       `json:"type"`
	Seq           int64        `json:"seq"`
	RecordID      string       `json:"record_id"`
	FieldID       string       `json:"field_id"`
	Value         any          `json:"value"`
	PreviousValue any          `json:"previous_value"`
	Overwritten   bool         `json:"overwritten"`
	Version       int64        `json:"version"`
	ActorID       string       `json:"actor_id"`
	OpID          string       `json:"op_id,omitempty"`
	Duplicate     bool         `json:"duplicate,omitempty"`
	MergeReport   *mergeReport `json:"merge_report,omitempty"`
	// TextUpdate is the Yjs update of a text operation, so the other peers of the
	// table can integrate the same characters instead of replacing their whole
	// value with the rendered one.
	TextUpdate []byte    `json:"text_update,omitempty"`
	At         time.Time `json:"at"`
}

// recordEventFrame announces a record deletion or restore.
type recordEventFrame struct {
	Type     string    `json:"type"`
	Seq      int64     `json:"seq"`
	RecordID string    `json:"record_id"`
	Version  int64     `json:"version"`
	ActorID  string    `json:"actor_id"`
	At       time.Time `json:"at"`
}

// conflictFrame reports an operation the server refuses to arbitrate.
type conflictFrame struct {
	Type           string `json:"type"`
	ID             string `json:"id,omitempty"`
	RecordID       string `json:"record_id"`
	FieldID        string `json:"field_id,omitempty"`
	Reason         string `json:"reason"`
	CurrentVersion int64  `json:"current_version"`
	CurrentValue   any    `json:"current_value"`
}

// errorFrame reports one failed frame; the connection stays open unless the
// failure is a protocol-level error.
type errorFrame struct {
	Type    string         `json:"type"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	ID      string         `json:"id,omitempty"`
	Details map[string]any `json:"details,omitempty"`
}

// opsFrame carries one chunk of resumed operations.
type opsFrame struct {
	Type    string `json:"type"`
	Ops     []any  `json:"ops"`
	HasMore bool   `json:"has_more"`
}

// snapshotRequiredFrame tells a client that its cursor left the retained
// window; chunked snapshot frames follow.
type snapshotRequiredFrame struct {
	Type      string `json:"type"`
	Since     int64  `json:"since"`
	OldestSeq int64  `json:"oldest_seq"`
}

// snapshotFrame is one chunk of the snapshot.
type snapshotFrame struct {
	Type        string           `json:"type"`
	Records     []records.Record `json:"records"`
	Seq         int64            `json:"seq"`
	Chunk       int              `json:"chunk"`
	TotalChunks int              `json:"total_chunks"`
}

// presenceUser is one aggregated online member.
type presenceUser struct {
	UserID string `json:"user_id"`
	State  string `json:"state"`
}

// presenceOut is the aggregated presence broadcast.
type presenceOut struct {
	Type  string         `json:"type"`
	Users []presenceUser `json:"users"`
	At    time.Time      `json:"at"`
}

// cursorOut is one cursor forwarded to the other subscribers of the table.
type cursorOut struct {
	Type     string `json:"type"`
	UserID   string `json:"user_id"`
	RecordID string `json:"record_id"`
	FieldID  string `json:"field_id"`
	Offset   int    `json:"offset"`
}

// encode renders one frame as the JSON text message put on the wire.
func encode(v any) ([]byte, error) { return json.Marshal(v) }
