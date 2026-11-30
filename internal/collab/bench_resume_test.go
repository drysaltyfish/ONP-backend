package collab_test

import (
	"context"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/jackc/pgx/v5"
)

// BenchmarkResume10k measures the acceptance target (10000 operations caught up
// in under a second) on the loopback: 10000 retained operations through 20
// chunks of 500.
func BenchmarkResume10k(b *testing.B) {
	h := newHarness(b)
	tenantID, ownerID, tableID, title := newTable(b, h)
	token := h.token(tenantID, ownerID)
	recordID := h.createRecord(tableID, map[string]any{title.ID: "a"}, token)

	const total = 10_000
	rows := make([][]any, 0, total)
	now := time.Now().UTC()
	for i := 1; i <= total; i++ {
		rows = append(rows, []any{
			tenantID, tableID, int64(i), recordID, title.ID, ownerID, int64(1), int64(2),
			"cell_write", []byte(`"a"`), []byte(`"b"`), "", nil, "broadcast", now,
		})
	}
	ctx := context.Background()
	// The fixture record already wrote one operation; the benchmark replaces
	// the log with a clean 10000-row window.
	if _, err := h.pool.Exec(ctx, "DELETE FROM operations WHERE table_id=$1", tableID); err != nil {
		b.Fatalf("clear operations: %v", err)
	}
	if _, err := h.pool.CopyFrom(ctx, pgx.Identifier{"operations"},
		[]string{"tenant_id", "table_id", "seq", "record_id", "field_id", "actor_id",
			"base_version", "result_version", "kind", "before_value", "after_value",
			"request_id", "client_op_id", "broadcast_status", "created_at"},
		pgx.CopyFromRows(rows)); err != nil {
		b.Fatalf("seed operations: %v", err)
	}
	if _, err := h.pool.Exec(ctx, "UPDATE tables SET seq=$2 WHERE id=$1", tableID, total); err != nil {
		b.Fatalf("bump table sequence: %v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c := h.dial(tableID, token)
		c.hello(wait)
		c.send(map[string]any{"type": "resume", "since": 0})
		got := 0
		deadline := time.Now().Add(30 * time.Second)
		for got < total {
			f, err := c.next(time.Until(deadline))
			if err != nil {
				b.Fatalf("resume read: %v after %d ops", err, got)
			}
			if f.str("type") != collab.FrameOps {
				continue
			}
			got += len(f.list("ops"))
		}
		c.closeNow()
		if got != total {
			b.Fatalf("resumed %d of %d", got, total)
		}
	}
}
