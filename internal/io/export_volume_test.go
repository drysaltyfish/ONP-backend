package io_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// seedRows inserts n records of one table through SQL. The fixtures of a
// hundred thousand row export are not a product write path: creating them one
// transaction at a time would dominate the test, and the export only reads them.
func (h *harness) seedRows(tableID string, count int) {
	h.t.Helper()
	fields := h.fields(tableID)
	title := fields["标题"].ID
	_, err := h.stack.Pool.Exec(h.ctx(), `INSERT INTO records
		(id, tenant_id, table_id, data, version, created_at, updated_at)
		SELECT lpad(g::text, 26, '0'), $1, $2,
		       jsonb_build_object($3::text, 'row-' || g), 1, now(), now()
		FROM generate_series(1, $4::int) AS g`,
		h.tenant.TenantID, tableID, title, count)
	if err != nil {
		h.t.Fatalf("seed %d rows: %v", count, err)
	}
}

// TestExport100kRowsStreamsAndChecksumsTheArtifact is the volume case: the task
// finishes, reports every written row, and the stored artifact carries the byte
// size and the checksum of exactly the bytes the download serves.
func TestExport100kRowsStreamsAndChecksumsTheArtifact(t *testing.T) {
	if testing.Short() {
		t.Skip("the hundred thousand row export is the volume case")
	}
	const rows = 100000
	h := newHarness(t)
	table := h.tenant.App().Table()
	table.Record(map[string]any{"标题": "单个记录"})
	h.seedRows(table.TableID(), rows)

	job := h.submit(table.TableID(), map[string]any{"format": "csv"})
	finished := h.wait(job.ID)
	if finished.Status != "succeeded" {
		t.Fatalf("export status = %s error=%+v, want succeeded", finished.Status, finished.Error)
	}
	if finished.Rows != rows+1 {
		t.Fatalf("rows = %d, want %d", finished.Rows, rows+1)
	}
	if finished.Progress != 100 {
		t.Fatalf("progress = %d, want 100", finished.Progress)
	}
	code, body := h.download(finished.DownloadURL)
	if code != http.StatusOK {
		t.Fatalf("download = %d, want 200", code)
	}
	var byteSize int64
	var checksum, contentType string
	err := h.stack.Pool.QueryRow(h.ctx(),
		`SELECT byte_size, checksum_sha256, content_type FROM job_artifacts WHERE job_id=$1`,
		job.ID).Scan(&byteSize, &checksum, &contentType)
	if err != nil {
		t.Fatalf("read artifact metadata: %v", err)
	}
	if byteSize != int64(len(body)) {
		t.Fatalf("artifact byte_size = %d, want the %d downloaded bytes", byteSize, len(body))
	}
	sum := sha256.Sum256(body)
	if checksum != hex.EncodeToString(sum[:]) {
		t.Fatalf("artifact checksum = %q, want the sha256 of the downloaded bytes", checksum)
	}
	if contentType != "text/csv; charset=utf-8" {
		t.Fatalf("content type = %q, want text/csv", contentType)
	}
	// Every record is in the file: one header line plus one line per record.
	lines := 0
	for _, b := range body {
		if b == '\n' {
			lines++
		}
	}
	if lines != rows+2 {
		t.Fatalf("csv lines = %d, want %d (header + records)", lines, rows+2)
	}
}

// TestExportJobFailsWhenTheCallerHasNoReadScope locks the runtime failure path:
// a job whose creator cannot read the table is failed with the authorization
// error, leaves no artifact and writes the job.fail audit entry.
func TestExportJobFailsWhenTheCallerHasNoReadScope(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table(testutil.FieldSpec{Name: "备注", Type: fieldtype.Text})
	table.Record(map[string]any{"标题": "受保护"})

	actor := identity.Actor{
		UserID: h.tenant.UserID, TenantID: h.tenant.TenantID,
		Scopes: []string{identity.ScopeTenantAdmin},
	}
	member, err := h.stack.Runtime.Identity.CreateUser(h.ctx(), actor, identity.CreateUserRequest{
		Username: "outsider-1", Email: "outsider-1@example.test", Password: testutil.DefaultPassword,
	})
	if err != nil {
		t.Fatalf("create member: %v", err)
	}
	memberCtx := reqctx.WithTenantID(context.Background(), h.tenant.TenantID)
	memberCtx = reqctx.WithUserID(memberCtx, member.ID)
	// The submit endpoint refuses this request, so the job is queued directly:
	// that is the shape of a task whose creator lost the permission after the
	// submit, which the worker must still refuse.
	job, err := h.stack.Runtime.Jobs.Submit(memberCtx, jobs.SubmitInput{
		Type:   jobs.KindExport,
		Params: map[string]any{"table_id": table.TableID(), "format": "csv"},
	})
	if err != nil {
		t.Fatalf("submit job: %v", err)
	}

	status := h.waitJob(job.ID)
	if status.Status != "failed" {
		t.Fatalf("job = %+v, want failed", status)
	}
	res := h.do(http.MethodGet, "/v1/jobs/"+job.ID, nil)
	var body struct {
		Status string `json:"status"`
		Error  *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	decodeJSON(t, res, &body)
	if body.Error == nil || body.Error.Code != "perm.denied" {
		t.Fatalf("job error = %+v, want perm.denied", body.Error)
	}
	if artifacts := h.artifactCount(job.ID); artifacts != 0 {
		t.Fatalf("a failed export left %d artifacts behind", artifacts)
	}
	if audits := h.auditCount("job.fail", job.ID); audits != 1 {
		t.Fatalf("job.fail audit rows = %d, want 1", audits)
	}
}

// TestCancelledExportLeavesNoArtifact is the cancellation path: the job ends
// cancelled, the half written artifact is removed from the store and the
// cancellation is audited.
func TestCancelledExportLeavesNoArtifact(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table()
	h.seedRows(table.TableID(), 50000)

	job := h.submit(table.TableID(), map[string]any{"format": "csv"})
	res := h.do(http.MethodPost, "/v1/jobs/"+job.ID+"/cancel", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("cancel = %d %s", res.StatusCode, readAll(t, res))
	}
	status := h.waitJob(job.ID)
	if status.Status != "cancelled" {
		t.Fatalf("job = %+v, want cancelled", status)
	}
	if artifacts := h.artifactCount(job.ID); artifacts != 0 {
		t.Fatalf("a cancelled export left %d artifacts behind", artifacts)
	}
	leftovers, err := filepath.Glob(filepath.Join(h.dir, h.tenant.TenantID, job.ID, "*"))
	if err != nil {
		t.Fatalf("glob artifact dir: %v", err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("a cancelled export left files behind: %v", leftovers)
	}
	if audits := h.auditCount("job.cancel", job.ID); audits != 1 {
		t.Fatalf("job.cancel audit rows = %d, want 1", audits)
	}
}

// jobView is the projection waitJob polls.
type jobView struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Progress int    `json:"progress"`
}

// waitJob polls the generic job endpoint until the task reaches a terminal
// state.
func (h *harness) waitJob(id string) jobView {
	h.t.Helper()
	deadline := time.Now().Add(waitBudget(120 * time.Second))
	var last jobView
	for time.Now().Before(deadline) {
		res := h.do(http.MethodGet, "/v1/jobs/"+id, nil)
		if res.StatusCode == http.StatusTooManyRequests {
			res.Body.Close()
			time.Sleep(120 * time.Millisecond)
			continue
		}
		if res.StatusCode != http.StatusOK {
			h.t.Fatalf("get job %s = %d %s", id, res.StatusCode, readAll(h.t, res))
		}
		decodeJSON(h.t, res, &last)
		switch last.Status {
		case "succeeded", "failed", "cancelled", "expired":
			return last
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("job %s did not finish: %+v", id, last)
	return last
}

// artifactCount counts the artifacts of one job.
func (h *harness) artifactCount(jobID string) int {
	h.t.Helper()
	var count int
	if err := h.stack.Pool.QueryRow(h.ctx(),
		`SELECT count(*) FROM job_artifacts WHERE job_id=$1`, jobID).Scan(&count); err != nil {
		h.t.Fatalf("count artifacts: %v", err)
	}
	return count
}

// auditCount counts the audit rows of one action and resource.
func (h *harness) auditCount(action, resourceID string) int {
	h.t.Helper()
	var count int
	if err := h.stack.Pool.QueryRow(h.ctx(),
		`SELECT count(*) FROM audit_logs WHERE action=$1 AND resource_id=$2`, action, resourceID).Scan(&count); err != nil {
		h.t.Fatalf("count audit %s: %v", action, err)
	}
	return count
}
