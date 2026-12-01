package ports

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

// Subject identifies a principal affected by an event.
type Subject struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// Event is the payload carried over LISTEN/NOTIFY.
type Event struct {
	Kind     string    `json:"kind"`
	TenantID string    `json:"tenant_id"`
	Version  int64     `json:"version"`
	At       time.Time `json:"at"`
	Subjects []Subject `json:"subjects,omitempty"`
}

// AuditEvent is written in the caller's transaction by the audit slice.
type AuditEvent struct {
	TenantID     string
	ActorID      string
	Action       string
	ResourceType string
	ResourceID   string
	Before       any
	After        any
	RequestID    string
	At           time.Time
}

// AuditSink appends an audit entry atomically with the caller's work.
type AuditSink interface {
	Record(ctx context.Context, tx pgx.Tx, ev AuditEvent) error
}

// AuditOr returns sink, or a LogAudit writing through log when sink is nil.
func AuditOr(sink AuditSink, log *slog.Logger) AuditSink {
	if sink == nil {
		return LogAudit{Log: log}
	}
	return sink
}

// AlertEvent is emitted by any slice and persisted asynchronously.
type AlertEvent struct {
	TenantID string
	Level    string
	Source   string
	Summary  string
	Context  map[string]any
}

type AlertSink interface {
	Emit(ctx context.Context, ev AlertEvent)
}

// AlertOr returns sink, or a LogAlert writing through log when sink is nil.
func AlertOr(sink AlertSink, log *slog.Logger) AlertSink {
	if sink == nil {
		return LogAlert{Log: log}
	}
	return sink
}

type LogAudit struct{ Log *slog.Logger }

func (l LogAudit) Record(ctx context.Context, _ pgx.Tx, ev AuditEvent) error {
	if l.Log != nil {
		l.Log.InfoContext(ctx, "audit", "action", ev.Action, "resource_type", ev.ResourceType, "resource_id", ev.ResourceID)
	}
	return nil
}

type LogAlert struct{ Log *slog.Logger }

func (l LogAlert) Emit(ctx context.Context, ev AlertEvent) {
	if l.Log != nil {
		l.Log.ErrorContext(ctx, "alert", "level", ev.Level, "source", ev.Source, "summary", ev.Summary)
	}
}
