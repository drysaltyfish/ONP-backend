package io_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestHeaderOnlyFileIsRejected keeps a useless upload out of the queue: a file
// with a header row and no data row is a client mistake answered by the POST.
func TestHeaderOnlyFileIsRejected(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	res := h.post(tableID, h.tenant.UserID, uploadRequest{file: "名称,数量\n"})
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "validation.invalid" {
		t.Fatalf("code = %q, want validation.invalid", got)
	}
	if got := h.countJobs(); got != 0 {
		t.Fatalf("jobs = %d, want 0", got)
	}
}

// TestConfirmOfAnEmptyFileFails keeps the job honest when the staging sweep
// removed the upload before the worker opened it: the job fails, nothing is
// written.
func TestMissingStagedUploadFailsTheJob(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: csvOf("名称", "a")}))
	// Remove the staged file the way the 24h sweep would.
	if _, err := h.stack.Pool.Exec(h.ctxAs(h.tenant.UserID),
		"UPDATE jobs SET params = params || jsonb_build_object('file_path', '/tmp/not-a-staged-file.csv') WHERE id=$1",
		job.ID); err != nil {
		t.Fatalf("rewrite job parameters: %v", err)
	}
	failed := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusFailed)
	if failed.Error == nil || failed.Error.Code != "internal.error" {
		t.Fatalf("error = %v, want internal.error", failed.Error)
	}
	if got := h.countRecords(); got != 0 {
		t.Fatalf("records = %d, want 0", got)
	}
	// The attempt failed in the worker before it reached the write half. The
	// business audit must say so: import.fail is the forensic fact of a failed
	// import, wherever the failure happened.
	if actions := h.auditActions(job.ID); !slices.Contains(actions, "import.fail") {
		t.Fatalf("audit actions = %v, want an import.fail entry for the failed attempt", actions)
	}
}
