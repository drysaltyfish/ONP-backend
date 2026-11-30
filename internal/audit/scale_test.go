package audit_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// copyAuditRows bulk-loads audit rows so the scale tests stay fast.
func copyAuditRows(t *testing.T, pool *pgxpool.Pool, count int) {
	t.Helper()
	ctx := context.Background()
	base := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	rows := make([][]any, 0, count)
	for i := 0; i < count; i++ {
		rows = append(rows, []any{
			fmt.Sprintf("01HXSCALE%015d", i), "tenant-a", fmt.Sprintf("u%d", i%7),
			"group.create", "group", fmt.Sprintf("g%d", i), "req-scale", nil, nil,
			base.Add(time.Duration(i) * time.Second),
		})
	}
	_, err := pool.CopyFrom(ctx, pgx.Identifier{"audit_logs"},
		[]string{"id", "tenant_id", "actor_id", "action", "resource_type",
			"resource_id", "request_id", "before_summary", "after_summary", "created_at"},
		pgx.CopyFromRows(rows))
	if err != nil {
		t.Fatalf("bulk load audit rows: %v", err)
	}
}

func TestAuditQueryAtScale(t *testing.T) {
	h := newAPIHarness(t)
	copyAuditRows(t, h.pool, 100000)

	start := time.Now()
	res := h.do(http.MethodGet, "/v1/admin/audit?actor_id=u3&offset=0&limit=100", "tenant-a")
	elapsed := time.Since(start)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	body := res.json(t)
	if items, _ := body["items"].([]any); len(items) != 100 {
		t.Fatalf("items = %d, want 100", len(items))
	}
	if total, _ := body["total"].(float64); total < 14000 {
		t.Fatalf("total = %v, want the filtered population", body["total"])
	}
	if elapsed > 5*time.Second {
		t.Fatalf("filtered page over 100k rows took %v, want <= 5s", elapsed)
	}
}

func TestAuditExportTenThousandRows(t *testing.T) {
	h := newAPIHarness(t)
	copyAuditRows(t, h.pool, 10000)

	start := time.Now()
	res := h.do(http.MethodGet, "/v1/admin/audit/export", "tenant-a")
	elapsed := time.Since(start)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body[:min(len(res.body), 400)])
	}
	records, err := csv.NewReader(bytes.NewReader(res.body)).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	if len(records) != 10001 {
		t.Fatalf("csv rows = %d, want 10000 plus header", len(records))
	}
	if elapsed > 30*time.Second {
		t.Fatalf("10k row export took %v, want <= 30s", elapsed)
	}
}

func TestAuditExportEnforcesRealDefaultRowCap(t *testing.T) {
	h := newAPIHarness(t)
	copyAuditRows(t, h.pool, 100001)
	res := h.do(http.MethodGet, "/v1/admin/audit/export", "tenant-a")
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 for >100000 rows", res.status)
	}
	if code := res.code(t); code != "limit.export_too_large" {
		t.Fatalf("code = %q", code)
	}
}
