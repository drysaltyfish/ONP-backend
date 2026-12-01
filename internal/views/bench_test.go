package views_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

// benchRows is the seeded table size of the grouped read target in spec 7.3.
const benchRows = 100000

// benchSeedSQL inserts the rows straight into records: the benchmark measures
// the grouped read, not the write path, and a hundred thousand writes through
// the API would dominate every measurement.
const benchSeedSQL = `INSERT INTO records (id, tenant_id, table_id, data, version, created_at, updated_at)
SELECT 'R' || lpad(i::text, 25, '0'), $1, $2,
       jsonb_build_object($3::text, 'row-' || i,
                          $4::text, to_jsonb(CASE i %% 3 WHEN 0 THEN 'opt-a' WHEN 1 THEN 'opt-b' ELSE 'opt-c' END)),
       1, now(), now()
FROM generate_series(1, %d) AS i`

// BenchmarkViewGrouped100k is the grouped view read target of spec 7.3: one
// page of a hundred thousand row view grouped by one select dimension stays
// under 300 ms at p95. The read goes through the service seam, so the measured
// work is the group summary plus the page, without HTTP framing.
func BenchmarkViewGrouped100k(b *testing.B) {
	h := newHarness(b)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	stage := h.addField(tenant, owner, tableID, data.FieldInput{
		Name: "stage", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "opt-a", Name: "A"}, {ID: "opt-b", Name: "B"}, {ID: "opt-c", Name: "C"}},
	})
	ctx := context.Background()
	if _, err := h.Pool.Exec(ctx, fmt.Sprintf(benchSeedSQL, benchRows), tenant, tableID, primary.ID, stage.ID); err != nil {
		b.Fatalf("seed %d records: %v", benchRows, err)
	}
	if _, err := h.Pool.Exec(ctx, "UPDATE tables SET record_count=$1 WHERE id=$2", benchRows, tableID); err != nil {
		b.Fatalf("update record count: %v", err)
	}
	// A bulk load leaves the planner with stale statistics; production relies on
	// autovacuum, the benchmark does it explicitly so every run plans the same.
	if _, err := h.Pool.Exec(ctx, "ANALYZE records"); err != nil {
		b.Fatalf("analyze records: %v", err)
	}

	created := h.createView(tableID, tenant, owner, map[string]any{
		"name": "按阶段", "type": "grid",
		"config": map[string]any{"group": []any{stage.ID}},
	})
	viewID := lastID(b, created)
	svcCtx := h.ctx(tenant, owner)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page, err := h.Runtime.Views.Records(svcCtx, viewID, pagination.Form{Limit: 100})
		if err != nil {
			b.Fatalf("grouped read: %v", err)
		}
		if len(page.Items) != 100 || len(page.Groups) != 3 {
			b.Fatalf("page = %d rows, %d groups, want 100 rows and 3 groups", len(page.Items), len(page.Groups))
		}
	}
}
