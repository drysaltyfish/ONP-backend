package ports_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/ports"
)

// TestAlertOrDefaultsToLogAlert pins the default of the fourth constructor
// dependency: an unconfigured slice must still report its alerts, not drop
// them because the sink was nil.
func TestAlertOrDefaultsToLogAlert(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	sink := ports.AlertOr(nil, log)
	if _, ok := sink.(ports.LogAlert); !ok {
		t.Fatalf("AlertOr(nil) = %T, want ports.LogAlert", sink)
	}
	sink.Emit(context.Background(), ports.AlertEvent{
		TenantID: "ten-1", Level: "error", Source: "records.broadcast", Summary: "broadcast failed",
	})
	line := logs.String()
	if !strings.Contains(line, "records.broadcast") || !strings.Contains(line, "broadcast failed") {
		t.Fatalf("LogAlert did not report the alert through the logger: %q", line)
	}
}

type stubAlertSink struct{ emitted []ports.AlertEvent }

func (s *stubAlertSink) Emit(_ context.Context, ev ports.AlertEvent) {
	s.emitted = append(s.emitted, ev)
}

// TestAlertOrKeepsProvidedSink: the helper only fills a missing dependency; a
// slice that was given a sink (the audit queue in production) must keep it.
func TestAlertOrKeepsProvidedSink(t *testing.T) {
	sink := &stubAlertSink{}
	if got := ports.AlertOr(sink, slog.Default()); got != sink {
		t.Fatalf("AlertOr(s) = %T, want the provided sink", got)
	}
	sink.Emit(context.Background(), ports.AlertEvent{Summary: "x"})
	if len(sink.emitted) != 1 {
		t.Fatalf("provided sink received %d alerts, want 1", len(sink.emitted))
	}
}
