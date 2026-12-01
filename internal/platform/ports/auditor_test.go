package ports_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// recordingSink captures the events the auditor hands to the sink.
type recordingSink struct {
	events []ports.AuditEvent
	err    error
}

func (s *recordingSink) Record(_ context.Context, _ pgx.Tx, ev ports.AuditEvent) error {
	s.events = append(s.events, ev)
	return s.err
}

// The auditor fills the request-scoped columns the caller left empty, so every
// service does not have to repeat the context lookups.
func TestAuditorFillsEmptyFieldsFromContext(t *testing.T) {
	sink := &recordingSink{}
	clk := &clock.Fixed{T: time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)}
	ctx := reqctx.WithRequestID(reqctx.WithUserID(reqctx.WithTenantID(context.Background(), "tenant-1"), "user-1"), "req-1")

	ev := ports.AuditEvent{Action: "app.create", ResourceType: "app", ResourceID: "a1"}
	if err := ports.NewAuditor(sink, clk, slog.Default()).Record(ctx, nil, ev); err != nil {
		t.Fatalf("Record() = %v, want nil", err)
	}
	if len(sink.events) != 1 {
		t.Fatalf("sink received %d events, want 1", len(sink.events))
	}
	got := sink.events[0]
	if got.TenantID != "tenant-1" || got.ActorID != "user-1" || got.RequestID != "req-1" {
		t.Fatalf("defaults = %q/%q/%q, want tenant-1/user-1/req-1", got.TenantID, got.ActorID, got.RequestID)
	}
	if !got.At.Equal(clk.T) {
		t.Fatalf("At = %v, want the injected clock %v", got.At, clk.T)
	}
	if got.Action != "app.create" || got.ResourceID != "a1" {
		t.Fatalf("business fields were rewritten: %+v", got)
	}
}

// Explicit values win over the context: a system event may name another
// tenant than the caller's, and an imported event keeps its recorded time.
func TestAuditorKeepsProvidedFields(t *testing.T) {
	sink := &recordingSink{}
	clk := &clock.Fixed{T: time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)}
	ctx := reqctx.WithRequestID(reqctx.WithUserID(reqctx.WithTenantID(context.Background(), "ctx-tenant"), "ctx-user"), "ctx-req")
	at := time.Date(2024, 12, 24, 8, 0, 0, 0, time.UTC)

	ev := ports.AuditEvent{
		TenantID: "ev-tenant", ActorID: "ev-user", RequestID: "ev-req", At: at,
		Action: "app.create", ResourceType: "app", ResourceID: "a1",
	}
	if err := ports.NewAuditor(sink, clk, slog.Default()).Record(ctx, nil, ev); err != nil {
		t.Fatalf("Record() = %v, want nil", err)
	}
	got := sink.events[0]
	if got.TenantID != "ev-tenant" || got.ActorID != "ev-user" || got.RequestID != "ev-req" {
		t.Fatalf("explicit fields overwritten: %+v", got)
	}
	if !got.At.Equal(at) {
		t.Fatalf("At = %v, want the provided %v", got.At, at)
	}
}

// An audit failure must reach the caller unchanged: the business transaction
// rolls back, and nothing downgrades the failure into a log line.
func TestAuditorReturnsSinkError(t *testing.T) {
	sentinel := errors.New("audit store unavailable")
	sink := &recordingSink{err: sentinel}
	clk := &clock.Fixed{T: time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)}

	err := ports.NewAuditor(sink, clk, slog.Default()).Record(context.Background(), nil, ports.AuditEvent{Action: "app.create"})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Record() = %v, want the sink error", err)
	}
	if len(sink.events) != 1 {
		t.Fatalf("sink received %d events, want the event to be attempted once", len(sink.events))
	}
}

// The composition path passes AuditOr, so a nil sink still reaches the
// default LogAudit and never turns a business write into a panic.
func TestAuditorWithDefaultLogAudit(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	clk := &clock.Fixed{T: time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)}

	a := ports.NewAuditor(ports.AuditOr(nil, log), clk, log)
	if err := a.Record(context.Background(), nil, ports.AuditEvent{Action: "tenant.create", ResourceType: "tenant"}); err != nil {
		t.Fatalf("Record() with the default sink = %v, want nil", err)
	}
	if !strings.Contains(buf.String(), "tenant.create") {
		t.Fatalf("default sink wrote no audit line: %s", buf.String())
	}
}
