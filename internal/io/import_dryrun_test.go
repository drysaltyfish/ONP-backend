package io_test

import (
	"encoding/csv"
	"net/http"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestDryRunReportsTheFailingRowAndWritesNothing is the specification of the
// dry run: it validates every row against the real write path, reports the row
// number, the column and the reason, and leaves the table untouched.
func TestDryRunReportsTheFailingRowAndWritesNothing(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("名称,数量", "ok,1", "bad,not-a-number", "fine,3")

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file, dryRun: true}))
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)

	if got := h.countRecords(); got != 0 {
		t.Fatalf("the dry run wrote %d records, want 0", got)
	}
	if got := h.countOperations(); got != 0 {
		t.Fatalf("the dry run wrote %d operations, want 0", got)
	}
	if done.Result["error_count"] != float64(1) {
		t.Fatalf("error_count = %v, want 1 (result %v)", done.Result["error_count"], done.Result)
	}
	if done.Result["rows"] != float64(3) {
		t.Fatalf("rows = %v, want 3 (result %v)", done.Result["rows"], done.Result)
	}

	report := parseReport(t, h.artifact(done, h.tenant.UserID))
	if len(report) != 1 {
		t.Fatalf("report has %d rows, want 1: %v", len(report), report)
	}
	entry := report[0]
	if entry["row"] != "2" {
		t.Fatalf("row = %q, want 2: %v", entry["row"], entry)
	}
	if entry["column"] != "数量" {
		t.Fatalf("column = %q, want 数量: %v", entry["column"], entry)
	}
	if entry["code"] != "validation.invalid" {
		t.Fatalf("code = %q, want validation.invalid: %v", entry["code"], entry)
	}
	if !strings.Contains(entry["reason"], "decimal number") {
		t.Fatalf("reason = %q, want the field type explanation: %v", entry["reason"], entry)
	}
}

// TestDryRunReportsAMissingRequiredValue keeps the required check in the report:
// the rejection names the row and the column of the empty cell.
func TestDryRunReportsAMissingRequiredValue(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("名称,已确认", "ok,true", ",false")

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file, dryRun: true}))
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	report := parseReport(t, h.artifact(done, h.tenant.UserID))
	if len(report) != 1 {
		t.Fatalf("report = %v, want exactly one rejected row", report)
	}
	if report[0]["row"] != "2" || report[0]["column"] != "名称" {
		t.Fatalf("entry = %v, want row 2 column 名称", report[0])
	}
	if report[0]["code"] != "validation.invalid" {
		t.Fatalf("code = %q, want validation.invalid", report[0]["code"])
	}
}

// TestDryRunReportsACellTheFileCannotExpress covers the conversion layer: a
// checkbox cell that is neither true nor false is rejected before the write
// path sees it, and the report still names row and column.
func TestDryRunReportsACellTheFileCannotExpress(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("名称,已确认", "ok,maybe")

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file, dryRun: true}))
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	report := parseReport(t, h.artifact(done, h.tenant.UserID))
	if len(report) != 1 {
		t.Fatalf("report = %v, want one rejected row", report)
	}
	if report[0]["row"] != "1" || report[0]["column"] != "已确认" {
		t.Fatalf("entry = %v, want row 1 column 已确认", report[0])
	}
	if !strings.Contains(report[0]["reason"], "true or false") {
		t.Fatalf("reason = %q, want the checkbox explanation", report[0]["reason"])
	}
}

// TestImportRequiresTheUploadToBeMultipart keeps the transport contract: a JSON
// body on the upload endpoint is a client mistake, not an empty import.
func TestImportRequiresTheUploadToBeMultipart(t *testing.T) {
	h := newHarness(t)
	res := h.doAsUser(h.tenant.UserID, http.MethodPost, "/v1/tables/"+h.tableID()+"/imports", map[string]any{"file": "x"})
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", res.StatusCode, readAll(t, res))
	}
}

// parseReport decodes the dry-run report artifact into one map per line.
func parseReport(t *testing.T, body string) []map[string]string {
	t.Helper()
	reader := csv.NewReader(strings.NewReader(body))
	records, err := reader.ReadAll()
	if err != nil {
		t.Fatalf("parse report: %v (body %q)", err, body)
	}
	if len(records) == 0 {
		t.Fatalf("report is empty")
	}
	header := records[0]
	out := make([]map[string]string, 0, len(records)-1)
	for _, record := range records[1:] {
		entry := make(map[string]string, len(header))
		for i, name := range header {
			if i < len(record) {
				entry[name] = record[i]
			}
		}
		out = append(out, entry)
	}
	return out
}
