package io_test

import (
	"context"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// BenchmarkExport100k is the volume target of the milestone (spec 7.3): a
// hundred thousand row CSV export finishes in one streaming pass. The fixture is
// inserted through SQL because the benchmark measures the export, not the record
// write path, and creating a hundred thousand records one transaction at a time
// would dominate the measurement.
func BenchmarkExport100k(b *testing.B) {
	b.Setenv("ARTIFACT_DIR", b.TempDir())
	stack := testutil.NewStackWith(b, testutil.StackOptions{Clock: &offsetClock{}})
	tenant := stack.Seed().Tenant()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stack.Runtime.Jobs.Start(ctx)
	appCtx := reqctx.WithTenantID(ctx, tenant.TenantID)
	appCtx = reqctx.WithUserID(appCtx, tenant.UserID)

	table := tenant.App().Table()
	tableID := table.TableID()
	fields, err := stack.Runtime.Data.ListFields(appCtx, tableID)
	if err != nil {
		b.Fatalf("list fields: %v", err)
	}
	title := ""
	for _, field := range fields {
		if field.IsPrimary {
			title = field.ID
		}
	}
	if _, err := stack.Pool.Exec(appCtx, `INSERT INTO records
		(id, tenant_id, table_id, data, version, created_at, updated_at)
		SELECT lpad(g::text, 26, '0'), $1, $2, jsonb_build_object($3::text, 'row-' || g), 1, now(), now()
		FROM generate_series(1, 100000) AS g`,
		tenant.TenantID, tableID, title); err != nil {
		b.Fatalf("seed rows: %v", err)
	}

	params := map[string]any{"table_id": tableID, "format": "csv"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		job, err := stack.Runtime.Jobs.Submit(appCtx, jobs.SubmitInput{Type: jobs.KindExport, Params: params})
		if err != nil {
			b.Fatalf("submit export: %v", err)
		}
		deadline := time.Now().Add(5 * time.Minute)
		for {
			current, err := stack.Runtime.Jobs.Get(appCtx, job.ID)
			if err != nil {
				b.Fatalf("get job: %v", err)
			}
			if current.Status.Terminal() {
				if current.Status != jobs.StatusSucceeded {
					b.Fatalf("export = %s %+v", current.Status, current.Error)
				}
				break
			}
			if time.Now().After(deadline) {
				b.Fatalf("export did not finish: %+v", current)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	b.StopTimer()
}

// BenchmarkImport50k is the import volume target of spec 7.3: fifty thousand
// rows land in one transaction inside the 120 s budget, and the job reports the
// committed outcome. Each iteration imports into a table of its own so a
// repeated run measures the import and not the constraints left by the
// previous one.
func BenchmarkImport50k(b *testing.B) {
	b.Setenv("ARTIFACT_DIR", b.TempDir())
	h := newHarness(b)
	file := csvOf("名称,数量", numberedRows(50_000, "1")...)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		table := h.tenant.App().NewTable()
		table.Field(testutil.FieldSpec{Name: "名称", Type: fieldtype.Text, Required: true})
		table.Field(testutil.FieldSpec{Name: "数量", Type: fieldtype.Number})
		tableID := table.TableID()
		b.StartTimer()
		job := jobOf(b, h.post(tableID, h.tenant.UserID, uploadRequest{file: file}))
		done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
		if done.Result["created"] != float64(50_000) {
			b.Fatalf("created = %v, want 50000", done.Result["created"])
		}
	}
}

