package ports

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Auditor is the single place a service appends an audit entry.
//
// It fills the request-scoped columns every slice would otherwise look up
// again, and it writes through the caller's transaction so an audit failure
// reaches the caller unchanged and rolls the business write back.
type Auditor struct {
	sink  AuditSink
	clock clock.Clock
	log   *slog.Logger
}

// NewAuditor builds the audit writer. A nil sink falls back to LogAudit and a
// nil clock to the system clock, so the zero-value composition still works.
func NewAuditor(sink AuditSink, clk clock.Clock, log *slog.Logger) Auditor {
	if log == nil {
		log = slog.Default()
	}
	return Auditor{sink: AuditOr(sink, log), clock: clock.Or(clk), log: log}
}

// Record appends ev inside tx, defaulting the columns the caller left empty
// from the request context and the clock. The sink error is returned as-is: a
// rejected audit entry must abort the business transaction.
func (a Auditor) Record(ctx context.Context, tx pgx.Tx, ev AuditEvent) error {
	if ev.TenantID == "" {
		ev.TenantID = reqctx.TenantID(ctx)
	}
	if ev.ActorID == "" {
		ev.ActorID = reqctx.UserID(ctx)
	}
	if ev.RequestID == "" {
		ev.RequestID = reqctx.RequestID(ctx)
	}
	if ev.At.IsZero() {
		ev.At = a.clock.Now()
	}
	if err := a.sink.Record(ctx, tx, ev); err != nil {
		a.log.ErrorContext(ctx, "audit append rejected; rolling back the business write",
			"action", ev.Action, "resource_type", ev.ResourceType,
			"request_id", ev.RequestID, "error", err)
		return err
	}
	return nil
}
