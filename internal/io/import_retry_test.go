package io_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestFailedImportCanBeRetried states the operational promise of
// docs/imports-exports.md §16: a failed import is re-run through
// POST /v1/jobs/{job_id}/retry with the same parameters, because the staged
// upload of a failed attempt is kept until a retry can use it. The retry
// succeeds once the conflict that failed the first attempt is gone.
func TestFailedImportCanBeRetried(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	unique := true
	if _, err := h.stack.Runtime.Data.UpdateField(h.ctx(), tableID, h.name.FieldID,
		data.FieldPatch{Unique: &unique}); err != nil {
		t.Fatalf("make the name column unique: %v", err)
	}
	conflict := h.table.Record(map[string]any{"名称": "重复"})

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: csvOf("名称", "重复")}))
	failed := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusFailed)
	if failed.Error == nil {
		t.Fatal("a failed import records its error")
	}

	if err := h.stack.Runtime.Records.DeleteRecord(h.ctx(), tableID, conflict.RecordID, nil); err != nil {
		t.Fatalf("clear the conflicting record: %v", err)
	}
	res := h.do(http.MethodPost, "/v1/jobs/"+job.ID+"/retry", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("retry = %d, want 200: %s", res.StatusCode, readAll(t, res))
	}
	var retried jobs.Job
	decodeJSON(t, res, &retried)
	if retried.ID == job.ID {
		t.Fatal("a retry queues a new record: the failed attempt stays history")
	}
	done := h.waitStatus(retried.ID, h.tenant.UserID, jobs.StatusSucceeded)
	if done.Result["created"] != float64(1) {
		t.Fatalf("created = %v, want 1 (result %v)", done.Result["created"], done.Result)
	}
	if got := h.countRecords(); got != 1 {
		t.Fatalf("records = %d, want the one imported row", got)
	}
}
