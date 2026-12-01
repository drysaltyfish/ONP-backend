package ports_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/bitnp/onp-backend/internal/platform/ports"
)

func TestAuditOrDefaultsToLogAudit(t *testing.T) {
	sink := ports.AuditOr(nil, slog.Default())
	if _, ok := sink.(ports.LogAudit); !ok {
		t.Fatalf("AuditOr(nil) = %T, want ports.LogAudit", sink)
	}
	if err := sink.Record(context.Background(), nil, ports.AuditEvent{Action: "test.record"}); err != nil {
		t.Fatalf("Record() = %v, want nil", err)
	}
}

type stubAuditSink struct{ recorded []ports.AuditEvent }

func (s *stubAuditSink) Record(_ context.Context, _ pgx.Tx, ev ports.AuditEvent) error {
	s.recorded = append(s.recorded, ev)
	return nil
}

func TestAuditOrKeepsProvidedSink(t *testing.T) {
	s := &stubAuditSink{}
	if got := ports.AuditOr(s, nil); got != s {
		t.Fatalf("AuditOr(s) = %T, want the provided sink", got)
	}
}
