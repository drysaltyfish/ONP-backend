package data_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// Benchmarks are not part of the default test run; ticket 12 owns the
// performance gate. Run with:
//
//	go test ./internal/data/ -run '^$' -bench . -benchtime 10x
//
// conversionRows is the seeded row count of the conversion benchmark. The
// ticket target is 100k rows: raise it for the acceptance run (the seeding
// happens outside the measured window, so only the conversion itself is
// measured).

const conversionRows = 10_000

func BenchmarkCreateTable(b *testing.B) {
	h := newHarness(b)
	tenantID := h.tenant("bench")
	alice := h.user(tenantID, "alice")
	appID := h.createApp(tenantID, alice, "Bench")
	// A tenant may only lower a limit, so the benchmark raises the global
	// ceiling to the value it needs before it writes the tenant override.
	h.raiseGlobalLimits(b, map[string]int{"limit.table_count": 1000})
	h.setTenantLimits(b, tenantID, map[string]int{"limit.table_count": 1000})
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		res := h.createTable(appID, tenantID, alice, fmt.Sprintf("bench-%d", index), nil)
		if res.status != http.StatusCreated {
			b.Fatalf("create table: %d %s", res.status, res.raw)
		}
		b.StopTimer()
		if got := h.delete("/v1/tables/"+res.str("id"), tenantID, alice); got.status != http.StatusNoContent {
			b.Fatalf("delete table: %d %s", got.status, got.raw)
		}
		b.StartTimer()
	}
}

func BenchmarkCreateField(b *testing.B) {
	h := newHarness(b)
	tenantID := h.tenant("bench")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Bench")
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		res := h.createField(tableID, tenantID, alice, map[string]any{
			"name": fmt.Sprintf("bench-%d", index), "type": "text",
		})
		if res.status != http.StatusCreated {
			b.Fatalf("create field: %d %s", res.status, res.raw)
		}
		b.StopTimer()
		if got := h.delete("/v1/tables/"+tableID+"/fields/"+res.str("id"), tenantID, alice); got.status != http.StatusNoContent {
			b.Fatalf("delete field: %d %s", got.status, got.raw)
		}
		b.StartTimer()
	}
}

// BenchmarkConvertFieldType measures number-to-text conversion, the widest
// whitelisted conversion (every row is rewritten and the index is rebuilt).
func BenchmarkConvertFieldType(b *testing.B) {
	h := newHarness(b)
	tenantID := h.tenant("bench")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Bench")
	ctx := h.as(tenantID, alice)
	text := fieldtype.Text
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		b.StopTimer()
		res := h.createField(tableID, tenantID, alice, map[string]any{
			"name": fmt.Sprintf("bench-%d", index), "type": "number", "property": map[string]any{"precision": 2},
		})
		if res.status != http.StatusCreated {
			b.Fatalf("create field: %d %s", res.status, res.raw)
		}
		fieldID := res.str("id")
		if _, err := h.pool.Exec(context.Background(), `INSERT INTO records
			(id, tenant_id, table_id, data, version, created_at, updated_at)
			SELECT 'bench-' || $1::text || '-' || g, $2, $3, jsonb_build_object($4::text, (g % 1000)::text), 1, now(), now()
			FROM generate_series(1, $5) AS g`, fmt.Sprintf("iter-%d", index), tenantID, tableID, fieldID, conversionRows); err != nil {
			b.Fatalf("seed records: %v", err)
		}
		b.StartTimer()
		if _, err := h.svc.UpdateField(ctx, tableID, fieldID, data.FieldPatch{Type: &text}); err != nil {
			b.Fatalf("convert field: %v", err)
		}
		b.StopTimer()
		if _, err := h.pool.Exec(context.Background(), "DELETE FROM records WHERE table_id=$1", tableID); err != nil {
			b.Fatalf("clean records: %v", err)
		}
		if got := h.delete("/v1/tables/"+tableID+"/fields/"+fieldID, tenantID, alice); got.status != http.StatusNoContent {
			b.Fatalf("delete field: %d %s", got.status, got.raw)
		}
		b.StartTimer()
	}
	b.ReportMetric(float64(conversionRows), "rows/op")
}
