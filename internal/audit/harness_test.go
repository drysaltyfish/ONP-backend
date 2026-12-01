package audit_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// harness is a thin adapter over testutil.Stack: the Stack owns the database,
// the assembled service graph and its lifecycle. Only the audit fixtures and
// assertions live here.
type harness struct {
	t     *testing.T
	pool  *pgxpool.Pool
	svc   *audit.Service
	clock *clock.Fixed
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	clk := &clock.Fixed{T: time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)}
	stack := testutil.NewStackWith(t, testutil.StackOptions{Clock: clk, KeepAuditIdle: true})
	return &harness{t: t, pool: stack.Pool, svc: stack.Runtime.Audit, clock: clk}
}

func (h *harness) count(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		h.t.Fatalf("count query: %v", err)
	}
	return n
}

func (h *harness) record(ev ports.AuditEvent) audit.Entry {
	h.t.Helper()
	ctx := context.Background()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		h.t.Fatalf("begin: %v", err)
	}
	if ev.TenantID == "" {
		ev.TenantID = "tenant-a"
	}
	if err := h.svc.Record(ctx, tx, ev); err != nil {
		_ = tx.Rollback(ctx)
		h.t.Fatalf("record: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		h.t.Fatalf("commit: %v", err)
	}
	page, err := h.svc.ListAudit(ctx, audit.Filter{TenantID: ev.TenantID}, pagination.Form{Limit: 100, Keyset: true})
	if err != nil {
		h.t.Fatalf("list: %v", err)
	}
	for _, item := range page.Items {
		if item.ResourceID == ev.ResourceID && item.Action == ev.Action {
			return item
		}
	}
	h.t.Fatalf("recorded entry for %s/%s not found", ev.Action, ev.ResourceID)
	return audit.Entry{}
}

func decode(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	if raw == nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	return out
}
