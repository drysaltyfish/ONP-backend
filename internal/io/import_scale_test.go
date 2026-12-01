package io_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestFiftyThousandRowsImportCompletely is the volume case of the ticket: every
// row lands, the sequence advances by the number of cells written, the job
// reports 100 and the operations are all suppressed.
func TestFiftyThousandRowsImportCompletely(t *testing.T) {
	if testing.Short() {
		t.Skip("the volume case runs only in the full suite")
	}
	h := newHarness(t)
	tableID := h.tableID()
	const rows = 50_000
	file := csvOf("名称,数量", numberedRows(rows, "1")...)

	started := time.Now()
	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file}))
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	t.Logf("imported %d rows in %s", rows, time.Since(started).Round(time.Millisecond))

	if done.Result["created"] != float64(rows) {
		t.Fatalf("created = %v, want %d", done.Result["created"], rows)
	}
	if got := h.countRecords(); got != rows {
		t.Fatalf("records = %d, want %d", got, rows)
	}
	// Two client-writable cells per row.
	if got := h.countOperations(); got != rows*2 {
		t.Fatalf("operations = %d, want %d", got, rows*2)
	}
	if got := h.tableSeq(); got != int64(rows*2) {
		t.Fatalf("table seq = %d, want %d", got, rows*2)
	}
	if got := h.countStatus("suppressed"); got != rows*2 {
		t.Fatalf("suppressed operations = %d, want %d", got, rows*2)
	}
	if done.Progress != 100 {
		t.Fatalf("progress = %d, want 100", done.Progress)
	}
}

// TestCancelRollsBackARunningImport is the cancellation promise: the running
// transaction rolls back, no record and no operation survives, and the job ends
// cancelled rather than failed.
func TestCancelRollsBackARunningImport(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("名称,数量", numberedRows(50_000, "1")...)

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file}))
	// Wait until the worker is actually writing, so the cancel hits a live
	// transaction instead of a queued job.
	h.waitFor(job.ID, h.tenant.UserID, func(current jobs.Job) bool {
		return current.Status == jobs.StatusRunning && current.Progress > 0
	})
	res := h.doAsUser(h.tenant.UserID, http.MethodPost, "/v1/jobs/"+job.ID+"/cancel", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("cancel status = %d (body %s)", res.StatusCode, readAll(t, res))
	}
	cancelled := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusCancelled)
	if cancelled.Result != nil {
		t.Fatalf("a cancelled job reported a result: %v", cancelled.Result)
	}
	if got := h.countRecords(); got != 0 {
		t.Fatalf("records = %d, want 0 after a cancelled import", got)
	}
	if got := h.countOperations(); got != 0 {
		t.Fatalf("operations = %d, want 0 after a cancelled import", got)
	}
	if got := h.tableSeq(); got != 0 {
		t.Fatalf("table seq = %d, want 0 after a cancelled import", got)
	}
}
