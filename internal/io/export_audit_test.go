package io_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// TestExportWritesTheExportAuditTrail pins the M2-19 contract fix of spec D3.7:
// an export is audited as an export, not only as a job. The submit entry names
// what was asked, the succeed entry names the artifact it produced, and the
// retention sweep closes the trail with export.expire while the task row stays
// readable.
func TestExportWritesTheExportAuditTrail(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table()
	table.Record(map[string]any{"标题": "审计轨迹"})

	job := h.submit(table.TableID(), map[string]any{"format": "csv"})
	finished := h.wait(job.ID)
	if finished.Status != "succeeded" {
		t.Fatalf("export = %+v, want a successful attempt", finished)
	}
	if got := h.auditCount("export.submit", job.ID); got != 1 {
		t.Fatalf("export.submit rows = %d, want 1", got)
	}
	if got := h.auditCount("export.succeed", job.ID); got != 1 {
		t.Fatalf("export.succeed rows = %d, want 1", got)
	}

	// The summary is the explainable minimum: the table and the format of the
	// request, the rows and the artifact of the outcome. It never carries a cell
	// value.
	var summary string
	if err := h.stack.Pool.QueryRow(h.ctx(),
		`SELECT after_summary::text FROM audit_logs WHERE action=$1 AND resource_id=$2`,
		"export.succeed", job.ID).Scan(&summary); err != nil {
		t.Fatalf("read export.succeed summary: %v", err)
	}
	for _, want := range []string{"artifact_id", "rows", "format"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("export.succeed summary = %s, want %q", summary, want)
		}
	}

	// The retention sweep closes the download window and records the export
	// event of the expired artifact.
	h.clk.Advance(8 * 24 * time.Hour)
	if _, err := h.stack.Runtime.Jobs.Expire(h.ctx()); err != nil {
		t.Fatalf("expire sweep: %v", err)
	}
	if got := h.auditCount("export.expire", job.ID); got != 1 {
		t.Fatalf("export.expire rows = %d, want 1", got)
	}
}

// TestFailedExportWritesTheFailureCode pins the failure half: an attempt the
// worker refuses is audited as failed with the API code, never with a message,
// which could quote a cell value. The job is queued by its creator and then
// refused at run time, the same shape as a permission lost after submit.
func TestFailedExportWritesTheFailureCode(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table(testutil.FieldSpec{Name: "备注", Type: fieldtype.Text})
	table.Record(map[string]any{"标题": "受保护"})

	actor := identity.Actor{
		UserID: h.tenant.UserID, TenantID: h.tenant.TenantID,
		Scopes: []string{identity.ScopeTenantAdmin},
	}
	member, err := h.stack.Runtime.Identity.CreateUser(h.ctx(), actor, identity.CreateUserRequest{
		Username: "outsider-audit-1", Email: "outsider-audit-1@example.test", Password: testutil.DefaultPassword,
	})
	if err != nil {
		t.Fatalf("create member: %v", err)
	}
	memberCtx := reqctx.WithTenantID(context.Background(), h.tenant.TenantID)
	memberCtx = reqctx.WithUserID(memberCtx, member.ID)
	job, err := h.stack.Runtime.Jobs.Submit(memberCtx, jobs.SubmitInput{
		Type:   jobs.KindExport,
		Params: map[string]any{"table_id": table.TableID(), "format": "csv"},
	})
	if err != nil {
		t.Fatalf("submit job: %v", err)
	}
	if status := h.waitJob(job.ID); status.Status != "failed" {
		t.Fatalf("job = %+v, want failed", status)
	}
	if got := h.auditCount("export.fail", job.ID); got != 1 {
		t.Fatalf("export.fail rows = %d, want 1", got)
	}
	var summary string
	if err := h.stack.Pool.QueryRow(h.ctx(),
		`SELECT after_summary::text FROM audit_logs WHERE action=$1 AND resource_id=$2`,
		"export.fail", job.ID).Scan(&summary); err != nil {
		t.Fatalf("read export.fail summary: %v", err)
	}
	if !strings.Contains(summary, "perm.denied") {
		t.Fatalf("export.fail summary = %s, want the API code perm.denied", summary)
	}
}
