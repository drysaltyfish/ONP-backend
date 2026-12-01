package io_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// TestExportDetailRechecksTheTableReadScope pins ticket 20 item 3: the export
// detail endpoint re-checks that the caller may still read the table, exactly
// like /v1/imports/{import_id} does (docs/imports-exports.md §14: the two
// detail endpoints answer the same 404). Without the re-check, losing the grant
// still returned the task, its row count and its expiry, which is task history
// of a table the caller can no longer read.
func TestExportDetailRechecksTheTableReadScope(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table(testutil.FieldSpec{Name: "备注", Type: fieldtype.Text})
	table.Record(map[string]any{"标题": "复核"})
	job := h.submit(table.TableID(), map[string]any{"format": "csv"})
	h.wait(job.ID)

	// The caller who submitted the export still reads the task.
	res := h.do(http.MethodGet, "/v1/exports/"+job.ID, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("owner detail = %d %s, want 200", res.StatusCode, readAll(t, res))
	}

	// A member of the same tenant without a grant on the table must not learn
	// the task, its row count or its expiry through this endpoint.
	stranger := h.newUser("stranger")
	res = h.doAs(h.tenant.TenantID, stranger, http.MethodGet, "/v1/exports/"+job.ID, nil)
	body := readAll(t, res)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("detail without table read = %d %s, want 404", res.StatusCode, body)
	}
	var exportError apiError
	if err := json.Unmarshal(body, &exportError); err != nil {
		t.Fatalf("decode export error %s: %v", body, err)
	}
	if exportError.Error.Code != "job.not_found" {
		t.Fatalf("export detail code = %q, want job.not_found", exportError.Error.Code)
	}

	// The import detail has enforced this since ticket 14; the twin endpoint
	// must answer the same way for the same situation.
	importJob := jobOf(t, h.post(h.tableID(), h.tenant.UserID, uploadRequest{file: csvOf("名称", "a")}))
	res = h.doAs(h.tenant.TenantID, stranger, http.MethodGet, "/v1/imports/"+importJob.ID, nil)
	importBody := readAll(t, res)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("import detail without table read = %d %s, want 404", res.StatusCode, importBody)
	}
	var importError apiError
	if err := json.Unmarshal(importBody, &importError); err != nil {
		t.Fatalf("decode import error %s: %v", importBody, err)
	}
	if importError.Error.Code != exportError.Error.Code {
		t.Fatalf("detail codes differ: export %q import %q", exportError.Error.Code, importError.Error.Code)
	}
}
