package records_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// --- helpers of the restore tests (ticket 08) ---

// maxSeq returns the highest sequence the table allocated so far, which is the
// target a restore of "everything up to now" names.
func (h *harness) maxSeq(tableID string) int64 {
	h.t.Helper()
	var seq int64
	if err := h.pool.QueryRow(context.Background(),
		"SELECT COALESCE(max(seq), 0) FROM operations WHERE table_id=$1", tableID).Scan(&seq); err != nil {
		h.t.Fatalf("read max seq: %v", err)
	}
	return seq
}

// operationRow is one stored operation as the restore tests inspect it.
type operationRow struct {
	seq           int64
	fieldID       string
	kind          string
	broadcast     string
	baseVersion   int64
	resultVersion int64
	before        any
	after         any
}

// operationAt reads one operation of a table.
func (h *harness) operationAt(tableID string, seq int64) operationRow {
	h.t.Helper()
	var (
		row           operationRow
		before, after []byte
	)
	if err := h.pool.QueryRow(context.Background(),
		"SELECT seq, COALESCE(field_id,''), kind, broadcast_status, base_version, result_version, "+
			"before_value, after_value FROM operations WHERE table_id=$1 AND seq=$2", tableID, seq).
		Scan(&row.seq, &row.fieldID, &row.kind, &row.broadcast, &row.baseVersion, &row.resultVersion,
			&before, &after); err != nil {
		h.t.Fatalf("read operation %d: %v", seq, err)
	}
	row.before = decodeOperationValue(before)
	row.after = decodeOperationValue(after)
	return row
}

// operationCount counts the operations of a table.
func (h *harness) operationCount(tableID string) int {
	h.t.Helper()
	return h.countRows("SELECT count(*) FROM operations WHERE table_id=$1", tableID)
}

// restoreAudits counts the history.restore audit entries of one table.
func (h *harness) restoreAudits(tableID string) int {
	h.t.Helper()
	return h.countRows("SELECT count(*) FROM audit_logs WHERE action=$1 AND resource_id=$2",
		"history.restore", tableID)
}

// decodeOperationValue decodes one jsonb value of an operation.
func decodeOperationValue(raw []byte) any {
	if len(raw) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return value
}

// startJobs launches the worker pool the table restore job runs on.
func (h *harness) startJobs() {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h.jobs.Start(ctx)
	h.t.Cleanup(cancel)
}

// waitJob polls the job through the API until predicate holds.
func (h *harness) waitJob(jobID, tenant, user string, predicate func(apiResponse) bool) apiResponse {
	h.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last apiResponse
	for time.Now().Before(deadline) {
		last = h.get("/v1/jobs/"+jobID, tenant, user)
		if last.status == http.StatusOK && predicate(last) {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("job %s did not reach the expected state; last = %s", jobID, last.raw)
	return last
}

// TestRecordRestoreReplaysEarlierPoint is the record-level seam: restoring a
// record to the sequence of its first write puts the old value back as a new
// cell write, bumps the version and appends to the history, and the suppressed
// operation is announced through one table_changed summary.
func TestRecordRestoreReplaysEarlierPoint(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "a"}, tenant, owner)
	id := created.str("id")
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{alpha.ID: "b"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("first update status = %d body %s", res.status, res.raw)
	}
	target := h.maxSeq(tableID)
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{alpha.ID: "c"}, "version": 2}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("second update status = %d body %s", res.status, res.raw)
	}
	h.publisher.reset()

	restored := h.post("/v1/records/"+id+"/history:restore",
		map[string]any{"to_seq": target}, tenant, owner)
	if restored.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", restored.status, restored.raw)
	}
	if got := restored.number("version"); got != 4 {
		t.Fatalf("version = %d, want 4: %s", got, restored.raw)
	}
	cell := restored.obj("data")
	if cell[alpha.ID] != "b" {
		t.Fatalf("restored value = %v, want b: %s", cell[alpha.ID], restored.raw)
	}
	if _, present := restored.body["warnings"]; present {
		t.Fatalf("a complete restore must not report warnings: %s", restored.raw)
	}

	// The replay is a new write: one more operation, before the current value.
	seq := h.maxSeq(tableID)
	op := h.operationAt(tableID, seq)
	if op.fieldID != alpha.ID || op.kind != "cell_write" {
		t.Fatalf("restored operation = %+v", op)
	}
	if op.before != "c" || op.after != "b" {
		t.Fatalf("restored operation before/after = %v/%v, want c/b", op.before, op.after)
	}
	if op.baseVersion != 3 || op.resultVersion != 4 {
		t.Fatalf("restored operation versions = %d/%d, want 3/4", op.baseVersion, op.resultVersion)
	}
	if op.broadcast != "suppressed" {
		t.Fatalf("restored operation broadcast = %q, want suppressed", op.broadcast)
	}

	// The history shows the restore as a new entry of the same field.
	history := h.get("/v1/records/"+id+"/history", tenant, owner)
	if history.status != http.StatusOK {
		t.Fatalf("history status = %d body %s", history.status, history.raw)
	}
	entries := history.list("items")
	// The create wrote two cells (title and 甲), the two updates one each and the
	// restore one more: five entries, the restore newest.
	if len(entries) != 5 {
		t.Fatalf("history entries = %d, want 5: %s", len(entries), history.raw)
	}
	newest, _ := entries[0].(map[string]any)
	if newest["seq"] != float64(seq) || newest["after"] != "b" || newest["before"] != "c" {
		t.Fatalf("newest history entry = %v: %s", newest, history.raw)
	}

	// Suppressed cells are never replayed one by one: the subscribers get one
	// summary frame for the committed bulk write.
	if events := h.publisher.list(); len(events) != 0 {
		t.Fatalf("restore broadcast %d per-cell events, want none: %+v", len(events), events)
	}
	summaries := h.publisher.summaryList()
	if len(summaries) != 1 {
		t.Fatalf("summary frames = %d, want 1", len(summaries))
	}
	if summaries[0].Reason != "restore" || summaries[0].RecordsChanged != 1 ||
		summaries[0].SeqFrom != seq || summaries[0].SeqTo != seq || summaries[0].ActorID != owner {
		t.Fatalf("summary frame = %+v", summaries[0])
	}
	if got := h.restoreAudits(tableID); got != 1 {
		t.Fatalf("history.restore audit entries = %d, want 1", got)
	}
}

// batchCreateRecords creates the records through the batch endpoint, in chunks
// that respect limit.batch_size.
func (h *harness) batchCreateRecords(tableID, tenant, user string, cells []map[string]any) {
	h.t.Helper()
	const chunk = 500
	for start := 0; start < len(cells); start += chunk {
		end := start + chunk
		if end > len(cells) {
			end = len(cells)
		}
		items := make([]map[string]any, 0, end-start)
		for _, cell := range cells[start:end] {
			items = append(items, map[string]any{"data": cell})
		}
		res := h.post("/v1/tables/"+tableID+"/records:batchCreate", map[string]any{"records": items}, tenant, user)
		if res.status != http.StatusOK {
			h.t.Fatalf("batch create [%d:%d] status = %d body %s", start, end, res.status, res.raw)
		}
	}
}

// TestRecordRestoreToPointBeforeCreationClearsEveryCell restores a record to a
// point that predates it: every cell of the record that the replay cannot
// answer for is cleared, including a value that was cleared once already.
func TestRecordRestoreToPointBeforeCreationClearsEveryCell(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})
	beta := h.addField(tenant, owner, tableID, data.FieldInput{Name: "乙", Type: fieldtype.Text})

	// The first record keeps the window open at its creation sequence.
	h.mustCreate(tableID, map[string]any{title.ID: "A", alpha.ID: "a"}, tenant, owner)
	first := h.maxSeq(tableID)
	created := h.mustCreate(tableID, map[string]any{title.ID: "B", alpha.ID: "b", beta.ID: "y"}, tenant, owner)
	id := created.str("id")
	// Clear 乙 and move 甲: the record now holds a value, a cleared cell and a
	// cell that never had one.
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{alpha.ID: "b2", beta.ID: nil}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}
	before := h.operationCount(tableID)

	restored := h.post("/v1/records/"+id+"/history:restore", map[string]any{"to_seq": first}, tenant, owner)
	if restored.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", restored.status, restored.raw)
	}
	if got := restored.number("version"); got != 3 {
		t.Fatalf("version = %d, want 3: %s", got, restored.raw)
	}
	stored := h.recordData(id)
	for _, field := range []data.Field{title, alpha, beta} {
		if _, present := stored[field.ID]; present {
			t.Fatalf("field %q survived a replay to before creation: %v", field.Name, stored)
		}
	}
	if warnings, present := restored.body["warnings"]; present {
		t.Fatalf("clearing every cell must not warn: %v", warnings)
	}
	// The title and 甲 held a value and were cleared; 乙 was already empty, so it
	// needs no write.
	if got, want := h.operationCount(tableID), before+2; got != want {
		t.Fatalf("operations = %d, want %d", got, want)
	}
}

// TestRecordRestoreSkipsDeletedField keeps the replay honest when the schema
// moved: the deleted field is skipped with a warning and every other cell is
// restored.
func TestRecordRestoreSkipsDeletedField(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})
	beta := h.addField(tenant, owner, tableID, data.FieldInput{Name: "乙", Type: fieldtype.Text})

	created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "a", beta.ID: "y"}, tenant, owner)
	id := created.str("id")
	target := h.maxSeq(tableID)
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{alpha.ID: "b"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}
	if err := h.data.DeleteField(h.ctx(tenant, owner), tableID, beta.ID); err != nil {
		t.Fatalf("delete field: %v", err)
	}

	restored := h.post("/v1/records/"+id+"/history:restore", map[string]any{"to_seq": target}, tenant, owner)
	if restored.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", restored.status, restored.raw)
	}
	data := h.recordData(id)
	if data[alpha.ID] != "a" {
		t.Fatalf("restored 甲 = %v, want a", data[alpha.ID])
	}
	if _, present := data[beta.ID]; present {
		t.Fatalf("the deleted field must stay deleted: %v", data)
	}
	warnings, _ := restored.body["warnings"].([]any)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one for the deleted field: %s", restored.body["warnings"], restored.raw)
	}
	warning, _ := warnings[0].(map[string]any)
	if warning["code"] != "field.deleted" || warning["field_id"] != beta.ID {
		t.Fatalf("warning = %v", warning)
	}
}

// TestRecordRestoreRejectsPointOutsideTheRetentionWindow pins the 422 of a
// target the retained operations can no longer answer, and the fact that it
// leaves no write behind.
func TestRecordRestoreRejectsPointOutsideTheRetentionWindow(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	createdAt := h.clock.Now()
	created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "a"}, tenant, owner)
	id := created.str("id")
	createSeq := h.maxSeq(tableID)
	var earliestRetained int64
	if err := h.pool.QueryRow(context.Background(),
		"SELECT min(seq) FROM operations WHERE table_id=$1", tableID).Scan(&earliestRetained); err != nil {
		t.Fatalf("read the earliest operation: %v", err)
	}
	h.clock.Set(createdAt.Add(time.Minute))
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{alpha.ID: "b"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}
	before := h.operationCount(tableID)

	// A target instant before the oldest retained operation.
	old := h.post("/v1/records/"+id+"/history:restore",
		map[string]any{"to_time": createdAt.Add(-time.Second).Format(time.RFC3339)}, tenant, owner)
	if old.status != http.StatusUnprocessableEntity || old.code() != "validation.history_unavailable" {
		t.Fatalf("status=%d code=%q body %s", old.status, old.code(), old.raw)
	}
	if details := old.details(); details["earliest_restorable_seq"] != float64(earliestRetained) {
		t.Fatalf("details = %v, want earliest_restorable_seq %d", details, earliestRetained)
	}

	// The same answer once the create ages out of the window: the earliest
	// retained operation is the update, so a target at the create is unavailable.
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE operations SET created_at = created_at - interval '200 days' "+
			"WHERE table_id=$1 AND seq <= $2", tableID, createSeq); err != nil {
		t.Fatalf("age the create operations: %v", err)
	}
	aged := h.post("/v1/records/"+id+"/history:restore", map[string]any{"to_seq": createSeq}, tenant, owner)
	if aged.status != http.StatusUnprocessableEntity || aged.code() != "validation.history_unavailable" {
		t.Fatalf("status=%d code=%q body %s", aged.status, aged.code(), aged.raw)
	}
	if got := h.operationCount(tableID); got != before {
		t.Fatalf("a rejected restore wrote %d operations", got-before)
	}
	if data := h.recordData(id); data[alpha.ID] != "b" {
		t.Fatalf("a rejected restore changed the record: %v", data)
	}
}

// TestRecordRestoreRestoresTheAfterValueOfATargetInstant is the time-based
// form of the replay: the target instant selects the operations committed at or
// before it, so the value of the first update comes back.
func TestRecordRestoreRestoresTheAfterValueOfATargetInstant(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	start := h.clock.Now()
	created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "a"}, tenant, owner)
	id := created.str("id")
	h.clock.Set(start.Add(time.Minute))
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{alpha.ID: "b"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("first update status = %d body %s", res.status, res.raw)
	}
	target := h.clock.Now()
	h.clock.Set(start.Add(2 * time.Minute))
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{alpha.ID: "c"}, "version": 2}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("second update status = %d body %s", res.status, res.raw)
	}

	restored := h.post("/v1/records/"+id+"/history:restore",
		map[string]any{"to_time": target.Format(time.RFC3339)}, tenant, owner)
	if restored.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", restored.status, restored.raw)
	}
	if data := h.recordData(id); data[alpha.ID] != "b" {
		t.Fatalf("restored 甲 = %v, want b", data[alpha.ID])
	}
	if got := restored.number("version"); got != 4 {
		t.Fatalf("version = %d, want 4: %s", got, restored.raw)
	}
}

// TestRecordRestoreRequiresRecordUpdateAndTenant keeps the endpoint behind the
// same gate as the write it performs: a read-only caller is refused and a record
// of another tenant does not exist.
func TestRecordRestoreRequiresRecordUpdateAndTenant(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	reader := h.user(tenant, "reader")
	h.roleWithScope(tenant, owner, appID, tableID, reader,
		map[string][]string{"record": {"read"}}, nil, nil)

	created := h.mustCreate(tableID, map[string]any{title.ID: "t"}, tenant, owner)
	id := created.str("id")
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "u"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}
	denied := h.post("/v1/records/"+id+"/history:restore", map[string]any{"to_seq": 1}, tenant, reader)
	if denied.status != http.StatusForbidden || denied.code() != "perm.denied" {
		t.Fatalf("status=%d code=%q body %s", denied.status, denied.code(), denied.raw)
	}

	other := h.tenant("other")
	otherOwner := h.user(other, "owner")
	foreign := h.post("/v1/records/"+id+"/history:restore", map[string]any{"to_seq": 1}, other, otherOwner)
	if foreign.status != http.StatusNotFound || foreign.code() != "resource.not_found" {
		t.Fatalf("cross tenant status=%d code=%q body %s", foreign.status, foreign.code(), foreign.raw)
	}
}
