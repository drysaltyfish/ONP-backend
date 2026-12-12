package io_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestConfirmWritesEveryRowInOneTransaction is the confirmed-import contract:
// every row lands, the sequence advances by exactly the operations written, and
// every operation is suppressed because one summary frame replaces the replay.
func TestConfirmWritesEveryRowInOneTransaction(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("名称,数量", numberedRows(200, "7")...)

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file}))
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)

	if done.Result["created"] != float64(200) {
		t.Fatalf("created = %v, want 200 (result %v)", done.Result["created"], done.Result)
	}
	if done.Progress != 100 {
		t.Fatalf("progress = %d, want 100", done.Progress)
	}
	if got := h.countRecords(); got != 200 {
		t.Fatalf("records = %d, want 200", got)
	}
	// Two client-writable cells per row: name and quantity.
	if got := h.countOperations(); got != 400 {
		t.Fatalf("operations = %d, want 400", got)
	}
	if got := h.tableSeq(); got != 400 {
		t.Fatalf("table seq = %d, want 400", got)
	}
	if got := h.countStatus("suppressed"); got != 400 {
		t.Fatalf("suppressed operations = %d, want 400", got)
	}
	if done.Result["seq_from"] != float64(1) || done.Result["seq_to"] != float64(400) {
		t.Fatalf("seq range = %v..%v, want 1..400", done.Result["seq_from"], done.Result["seq_to"])
	}
	// A suppressed operation is still history: the record-level endpoint reads
	// the log regardless of the broadcast state.
	history := h.doAsUser(h.tenant.UserID, http.MethodGet, "/v1/records/"+h.anyRecordID()+"/history", nil)
	if history.StatusCode != http.StatusOK {
		t.Fatalf("record history status = %d (body %s)", history.StatusCode, readAll(t, history))
	}
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(readAll(t, history), &page); err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if len(page.Items) == 0 {
		t.Fatalf("the imported records have no history entries")
	}
	if page.Items[0]["kind"] != "cell_write" {
		t.Fatalf("history entry kind = %v, want cell_write", page.Items[0]["kind"])
	}
}

// TestFailureRollsBackTheWholeImport pins the single-transaction promise: one
// bad row anywhere rolls every row and every operation back and names the row.
func TestFailureRollsBackTheWholeImport(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	rows := numberedRows(1999, "1")
	rows = append(rows, "broken,not-a-number")
	file := csvOf("名称,数量", rows...)

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file}))
	failed := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusFailed)

	if failed.Error == nil {
		t.Fatalf("the failed job carries no error")
	}
	if failed.Error.Code != "validation.invalid" {
		t.Fatalf("error code = %q, want validation.invalid", failed.Error.Code)
	}
	if want := "row 2000"; !strings.Contains(failed.Error.Message, want) {
		t.Fatalf("error message = %q, want it to name %q", failed.Error.Message, want)
	}
	if got := h.countRecords(); got != 0 {
		t.Fatalf("records = %d, want 0 after a rolled-back import", got)
	}
	if got := h.countOperations(); got != 0 {
		t.Fatalf("operations = %d, want 0 after a rolled-back import", got)
	}
	if got := h.tableSeq(); got != 0 {
		t.Fatalf("table seq = %d, want 0 after a rolled-back import", got)
	}
}

// TestFileLimitIsA413 keeps the size limit on the request: the transport refuses
// the upload and no job is created.
func TestFileLimitIsA413(t *testing.T) {
	h := newHarness(t)
	h.setLimit("limit.import_file_bytes", 1024)
	tableID := h.tableID()
	file := csvOf("名称", strings.Repeat("x", 2048))

	res := h.post(tableID, h.tenant.UserID, uploadRequest{file: file})
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body %s)", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "limit.import_file_exceeded" {
		t.Fatalf("code = %q, want limit.import_file_exceeded", got)
	}
	if got := h.countJobs(); got != 0 {
		t.Fatalf("jobs = %d, want 0", got)
	}
}

// TestRowLimitIsA422 keeps the row limit on the request as well: a file over
// limit.import_rows is refused before it becomes a job.
func TestRowLimitIsA422(t *testing.T) {
	h := newHarness(t)
	h.setLimit("limit.import_rows", 3)
	tableID := h.tableID()
	file := csvOf("名称,数量", numberedRows(4, "1")...)

	res := h.post(tableID, h.tenant.UserID, uploadRequest{file: file})
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "limit.import_rows_exceeded" {
		t.Fatalf("code = %q, want limit.import_rows_exceeded", got)
	}
	if got := h.countRecords(); got != 0 {
		t.Fatalf("records = %d, want 0", got)
	}
	if got := h.countJobs(); got != 0 {
		t.Fatalf("jobs = %d, want 0", got)
	}
}

// TestUploadRequiresRecordCreate keeps the authorization boundary: an import is
// a write and needs record:create.
func TestUploadRequiresRecordCreate(t *testing.T) {
	h := newHarness(t)
	stranger := h.newUser("stranger")
	res := h.post(h.tableID(), stranger, uploadRequest{file: csvOf("名称", "a")})
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body %s)", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "perm.denied" {
		t.Fatalf("code = %q, want perm.denied", got)
	}
}

// TestDryRunReportsTheRowScope is spec D8.5: a bulk write validates the target
// row against the caller row predicate, and the dry run reports it instead of
// waiting for the confirmation.
func TestDryRunReportsTheRowScope(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	editor := h.newUser("scoped")
	h.grantRole(editor, map[string][]string{"record": {"read", "create"}},
		map[string]any{"field": h.note.FieldID, "op": "eq", "value": "keep"}, nil)

	file := csvOf("名称,备注", "inside,keep", "outside,drop")
	job := jobOf(t, h.post(tableID, editor, uploadRequest{file: file, dryRun: true}))
	done := h.waitStatus(job.ID, editor, jobs.StatusSucceeded)
	report := parseReport(t, h.artifact(done, editor))
	if len(report) != 1 {
		t.Fatalf("report = %v, want exactly the out-of-scope row", report)
	}
	if report[0]["row"] != "2" {
		t.Fatalf("row = %q, want 2", report[0]["row"])
	}
	if report[0]["code"] != "perm.row_forbidden" {
		t.Fatalf("code = %q, want perm.row_forbidden", report[0]["code"])
	}
}

// TestDryRunReportsAnUnwritableField is the other half of D8.5: a column the
// caller may not write is reported per row, not silently dropped.
func TestDryRunReportsAnUnwritableField(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	editor := h.newUser("fieldscoped")
	h.grantRole(editor, map[string][]string{"record": {"read", "create"}}, nil,
		map[string]any{h.note.FieldID: map[string]any{"write": false}})

	file := csvOf("名称,备注", "a,secret")
	job := jobOf(t, h.post(tableID, editor, uploadRequest{file: file, dryRun: true}))
	done := h.waitStatus(job.ID, editor, jobs.StatusSucceeded)
	report := parseReport(t, h.artifact(done, editor))
	if len(report) != 1 {
		t.Fatalf("report = %v, want one rejected row", report)
	}
	if report[0]["code"] != "field.forbidden" {
		t.Fatalf("code = %q, want field.forbidden", report[0]["code"])
	}
	if report[0]["column"] != "备注" {
		t.Fatalf("column = %q, want 备注", report[0]["column"])
	}
}

// TestImportListPaginatesByOffset covers the list contract: newest first, an
// offset page with a total, and only this table imports.
func TestImportListPaginatesByOffset(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	for i := 0; i < 3; i++ {
		job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: csvOf("名称", "a"), dryRun: true}))
		h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	}

	first := h.listImports(tableID, "?limit=2")
	if len(first.Items) != 2 || first.Total != 3 {
		t.Fatalf("first page = %d items, total %d; want 2 and 3", len(first.Items), first.Total)
	}
	second := h.listImports(tableID, "?limit=2&offset=2")
	if len(second.Items) != 1 || second.Total != 3 {
		t.Fatalf("second page = %d items, total %d; want 1 and 3", len(second.Items), second.Total)
	}
	for _, item := range append(first.Items, second.Items...) {
		if item.Type != jobs.KindImport {
			t.Fatalf("the list returned a %s job", item.Type)
		}
	}
}

// TestImportDetailIsTenantAndTypeScoped keeps the detail endpoint from becoming
// a job reader: another type and another table are both a 404.
func TestImportDetailIsTenantAndTypeScoped(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: csvOf("名称", "a"), dryRun: true}))
	h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)

	res := h.doAsUser(h.tenant.UserID, http.MethodGet, "/v1/imports/"+job.ID, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("detail status = %d (body %s)", res.StatusCode, readAll(t, res))
	}

	missing := h.doAsUser(h.tenant.UserID, http.MethodGet, "/v1/imports/01JZZZZZZZZZZZZZZZZZZZZZZZ", nil)
	if missing.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown detail status = %d, want 404", missing.StatusCode)
	}

	other, err := h.stack.Runtime.Jobs.Submit(h.ctxAs(h.tenant.UserID), jobs.SubmitInput{
		Type: jobs.KindExport, Params: map[string]any{"table_id": tableID},
	})
	if err != nil {
		t.Fatalf("submit export job: %v", err)
	}
	wrongType := h.doAsUser(h.tenant.UserID, http.MethodGet, "/v1/imports/"+other.ID, nil)
	if wrongType.StatusCode != http.StatusNotFound {
		t.Fatalf("export detail through /imports status = %d, want 404", wrongType.StatusCode)
	}
}

// recordPage is one page of the record list as the import contract reads it.
type recordPage struct {
	Items []struct {
		ID             string   `json:"id"`
		CanWrite       *bool    `json:"can_write"`
		FieldsWritable []string `json:"fields_writable"`
	} `json:"items"`
	Total int `json:"total"`
}

// holdsField reports whether fields holds fieldID.
func holdsField(fields []string, fieldID string) bool {
	for _, candidate := range fields {
		if candidate == fieldID {
			return true
		}
	}
	return false
}

// createRecordAs creates one record through the API as one principal and
// returns its id.
func (h *harness) createRecordAs(userID string, data map[string]any) string {
	h.t.Helper()
	res := h.doAsUser(userID, http.MethodPost, "/v1/tables/"+h.tableID()+"/records", map[string]any{"data": data})
	if res.StatusCode != http.StatusCreated {
		h.t.Fatalf("create record = %d %s, want 201", res.StatusCode, readAll(h.t, res))
	}
	var record struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(readAll(h.t, res), &record); err != nil {
		h.t.Fatalf("decode record: %v", err)
	}
	return record.ID
}

// listRecordsAs reads one page of the fixture table as one principal.
func (h *harness) listRecordsAs(userID string) recordPage {
	h.t.Helper()
	res := h.doAsUser(userID, http.MethodGet, "/v1/tables/"+h.tableID()+"/records", nil)
	if res.StatusCode != http.StatusOK {
		h.t.Fatalf("list records = %d %s", res.StatusCode, readAll(h.t, res))
	}
	var page recordPage
	if err := json.Unmarshal(readAll(h.t, res), &page); err != nil {
		h.t.Fatalf("decode record page: %v", err)
	}
	return page
}

// TestImportDryRunAgreesWithWritability is the cross-path invariant: the
// capability the list publishes, the batch update and the import dry run are
// one decision, so a client that greys a row out from the list never meets a
// different answer on the write path.
//
// The ticket asked for "a listed row with can_write=false whose batchUpdate
// answers perm.row_forbidden". That row cannot exist: the read and write paths
// share one merged predicate, so a row that appears in the list is inside the
// writable scope by construction. The test therefore states the reachable form:
// a visible row is writable and both write paths accept it; an out-of-scope
// input is refused with perm.row_forbidden by the dry run and by the batch; and
// a can_write=false row exists only when the caller lacks record:update, where
// the refusal is the action-level perm.denied (see ADR-0017).
func TestImportDryRunAgreesWithWritability(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	editor := h.newUser("writable")
	h.grantRole(editor, map[string][]string{"record": {"read", "create", "update"}},
		map[string]any{"field": h.note.FieldID, "op": "eq", "value": "keep"}, nil)
	admin := h.tenant.UserID

	insideID := h.createRecordAs(admin, map[string]any{h.name.FieldID: "inside", h.note.FieldID: "keep"})
	outsideID := h.createRecordAs(admin, map[string]any{h.name.FieldID: "outside", h.note.FieldID: "drop"})

	// The list is the capability source: the visible row is writable, the
	// out-of-scope row is invisible rather than read-only.
	page := h.listRecordsAs(editor)
	if len(page.Items) != 1 || page.Items[0].ID != insideID {
		t.Fatalf("editor list = %+v, want only %s", page.Items, insideID)
	}
	item := page.Items[0]
	if item.CanWrite == nil || !*item.CanWrite {
		t.Fatalf("the visible row publishes can_write = %v, want true", item.CanWrite)
	}
	// The fixture table carries the primary field plus the four columns of the
	// import half; every one of them is writable for this role, and the
	// server-maintained fields are not.
	if !holdsField(item.FieldsWritable, h.name.FieldID) || !holdsField(item.FieldsWritable, h.note.FieldID) {
		t.Fatalf("fields_writable = %v, want it to hold %s and %s", item.FieldsWritable, h.name.FieldID, h.note.FieldID)
	}
	for _, fieldID := range item.FieldsWritable {
		if fieldID == "" {
			t.Fatalf("fields_writable holds an empty id: %v", item.FieldsWritable)
		}
	}

	// The batch update agrees with the published capability.
	update := map[string]any{"records": []map[string]any{{
		"id": insideID, "data": map[string]any{h.name.FieldID: "renamed"}, "version": float64(1),
	}}}
	res := h.doAsUser(editor, http.MethodPost, "/v1/tables/"+tableID+"/records:batchUpdate", update)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("batch update of the writable row = %d %s, want 200", res.StatusCode, readAll(t, res))
	}

	// The out-of-scope row is refused by the row predicate, both through the
	// batch path and through the dry run: the same code for the same input.
	res = h.doAsUser(editor, http.MethodPost, "/v1/tables/"+tableID+"/records:batchUpdate", map[string]any{
		"records": []map[string]any{{"id": outsideID, "data": map[string]any{h.name.FieldID: "x"}, "version": float64(1)}},
	})
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("batch update outside the scope = %d %s, want 403", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "perm.row_forbidden" {
		t.Fatalf("batch update code = %q, want perm.row_forbidden", got)
	}

	file := csvOf("名称,备注", "ok,keep", "bad,drop")
	job := jobOf(t, h.post(tableID, editor, uploadRequest{file: file, dryRun: true}))
	done := h.waitStatus(job.ID, editor, jobs.StatusSucceeded)
	report := parseReport(t, h.artifact(done, editor))
	if len(report) != 1 {
		t.Fatalf("report = %v, want exactly the out-of-scope row", report)
	}
	if report[0]["row"] != "2" || report[0]["code"] != "perm.row_forbidden" {
		t.Fatalf("report row = %v, want row 2 perm.row_forbidden", report[0])
	}

	// The field-level half of the same invariant: the published field set, the
	// batch update and the dry-run report are one decision as well.
	fieldScoped := h.newUser("fieldwritable")
	h.grantRole(fieldScoped, map[string][]string{"record": {"read", "create", "update"}}, nil,
		map[string]any{h.note.FieldID: map[string]any{"write": false}})
	fieldPage := h.listRecordsAs(fieldScoped)
	fieldSeen := false
	for _, row := range fieldPage.Items {
		if row.ID != insideID {
			continue
		}
		fieldSeen = true
		if row.CanWrite == nil || !*row.CanWrite {
			t.Fatalf("field-scoped list can_write = %v, want true", row.CanWrite)
		}
		if !holdsField(row.FieldsWritable, h.name.FieldID) || holdsField(row.FieldsWritable, h.note.FieldID) {
			t.Fatalf("fields_writable = %v, want the name and not the denied note", row.FieldsWritable)
		}
	}
	if !fieldSeen {
		t.Fatalf("the field-scoped reader does not see the row %s", insideID)
	}
	res = h.doAsUser(fieldScoped, http.MethodPost, "/v1/tables/"+tableID+"/records:batchUpdate", map[string]any{
		"records": []map[string]any{{"id": insideID, "data": map[string]any{h.note.FieldID: "x"}, "version": float64(2)}},
	})
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("batch update of a denied field = %d %s, want 403", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "field.forbidden" {
		t.Fatalf("batch update code = %q, want field.forbidden", got)
	}
	fieldJob := jobOf(t, h.post(tableID, fieldScoped, uploadRequest{file: csvOf("名称,备注", "another,secret"), dryRun: true}))
	fieldDone := h.waitStatus(fieldJob.ID, fieldScoped, jobs.StatusSucceeded)
	fieldReport := parseReport(t, h.artifact(fieldDone, fieldScoped))
	if len(fieldReport) != 1 || fieldReport[0]["code"] != "field.forbidden" {
		t.Fatalf("field report = %v, want one field.forbidden row", fieldReport)
	}

	// A can_write=false row is the missing-action case, and its write is
	// refused by the action check before the row predicate is consulted: the
	// capability never claims a row the write path would judge differently.
	viewer := h.newUser("viewer")
	h.grantRole(viewer, map[string][]string{"record": {"read"}}, nil, nil)
	viewed := h.listRecordsAs(viewer)
	if len(viewed.Items) == 0 {
		t.Fatalf("the read-only viewer sees no rows")
	}
	seen := false
	for _, row := range viewed.Items {
		if row.CanWrite == nil {
			t.Fatalf("row %s carries no can_write", row.ID)
		}
		if *row.CanWrite {
			t.Fatalf("read-only viewer: row %s publishes can_write = true", row.ID)
		}
		if len(row.FieldsWritable) != 0 {
			t.Fatalf("read-only viewer: row %s publishes fields_writable = %v", row.ID, row.FieldsWritable)
		}
		if row.ID == insideID {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("read-only viewer does not see the in-scope row %s", insideID)
	}
	res = h.doAsUser(viewer, http.MethodPost, "/v1/tables/"+tableID+"/records:batchUpdate", map[string]any{
		"records": []map[string]any{{"id": insideID, "data": map[string]any{h.name.FieldID: "y"}, "version": float64(2)}},
	})
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only batch update = %d %s, want 403", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "perm.denied" {
		t.Fatalf("read-only batch update code = %q, want perm.denied", got)
	}
}
