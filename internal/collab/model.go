// Package collab owns the realtime collaboration channel: the WebSocket
// handshake, the in-process per-table subscriber hub with ordered broadcast,
// the cell-write arbitration that reuses records.ApplyCell (last-write-wins,
// character-level CRDT text, and the paragraph merge it degrades to),
// presence/cursor transients, and the catch-up ("resume") and snapshot
// downgrade paths.
//
// It deliberately contains no second record write path: every record write goes
// through records.ApplyCell, every read through the record read scope and the
// query snapshot entry. The one thing it owns itself is the CRDT fact store of
// text cells (text_crdt and text_crdt_updates), because those tables are the
// source of truth the rendered value of records.data is derived from, and
// nothing outside this package may write them (spec D5.3, D5.5).
//
// See .scratch/m1-core/issues/10-realtime-collaboration.md, spec.md §8,
// .scratch/m2-presentation/issues/05-crdt-text.md, docs/crdt.md and
// docs/api/collab-protocol.md.
package collab

import (
	"time"
)

// Frame types of the protocol (docs/api/collab-protocol.md).
const (
	FrameHello            = "hello"
	FrameOp               = "op"
	FrameOpApplied        = "op_applied"
	FrameRecordDeleted    = "record_deleted"
	FrameRecordRestored   = "record_restored"
	FrameConflict         = "conflict"
	FrameError            = "error"
	FrameOps              = "ops"
	FrameSnapshotRequired = "snapshot_required"
	FrameSnapshot         = "snapshot"
	FramePresence         = "presence"
	FrameCursor           = "cursor"
	FrameResume           = "resume"
	// FrameTextState asks for the part of one text document this peer is missing
	// (spec D5.1). The answer is FrameTextUpdate or FrameTextSnapshot.
	FrameTextState    = "text_state"
	FrameTextUpdate   = "text_update"
	FrameTextSnapshot = "text_snapshot"
)

// Error codes carried by an error frame. They mirror the REST codes of the
// same failure so a client needs one table of codes.
const (
	CodeValidation      = "validation.invalid"
	CodeTokenMissing    = "auth.token_missing"
	CodeTokenInvalid    = "auth.token_invalid"
	CodeTenantSuspended = "tenant.suspended"
	CodeNotFound        = "resource.not_found"
	CodePermission      = "perm.denied"
	CodeBackpressure    = "collab.backpressure"
	CodeRateExceeded    = "limit.rate_exceeded"
	CodeMessageBytes    = "limit.message_bytes_exceeded"
	CodeTableDeleted    = "table.deleted"
	CodePermRevoked     = "perm.revoked"
)

// Close codes and reasons of the protocol.
const (
	CloseNormal        = 1000
	CloseGoingAway     = 1001
	ClosePolicy        = 1008
	CloseTooLarge      = 1009
	CloseTryAgain      = 1013
	CloseForbidden     = 4403
	reasonIdleTimeout  = "idle.timeout"
	reasonRateExceeded = "limit.rate_exceeded"
	reasonMessageBig   = "limit.message_bytes_exceeded"
	reasonBackpressure = "collab.backpressure"
	reasonTenant       = "tenant.suspended"
)

// Defaults used when the configuration service is absent or a key is zero.
const (
	DefaultMessageBytes         = 65_536
	DefaultInboundPerSecond     = 50
	DefaultQueueMessages        = 256
	DefaultQueueBytes           = 1_048_576
	DefaultSnapshotChunkRecords = 1_000
	DefaultResumeMaxOps         = 10_000
	DefaultRetention            = 168 * time.Hour
	DefaultHeartbeat            = 20 * time.Second
	DefaultIdle                 = 60 * time.Second
	DefaultWriteWait            = 10 * time.Second
	DefaultGapFlush             = time.Second
	DefaultCursorPerSecond      = 10
	DefaultCursorCellInterval   = 100 * time.Millisecond
	// MaxChunkRecords keeps a snapshot chunk within the query page protocol cap.
	MaxChunkRecords = 1_000
	// resumeChunkOps is the maximum number of operations in one "ops" frame.
	resumeChunkOps = 500
)

// Limits is the per-connection configuration snapshot. It is read once when
// the connection is established, so a configuration change applies to new
// connections only (ticket 10).
type Limits struct {
	MessageBytes         int
	InboundPerSecond     int
	QueueMessages        int
	QueueBytes           int
	SnapshotChunkRecords int
	ResumeMaxOps         int64
	// Retention is the legacy collab.retention_hours snapshot. The catch-up
	// window is now the retained operation log (history.retention_days) narrowed
	// by ResumeMaxOps, so resume does not consult this member; it stays in the
	// snapshot until the deprecated key leaves the configuration registry.
	Retention time.Duration
}
