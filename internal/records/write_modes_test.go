package records_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/records"
)

// ageOperations moves every operation of one record outside the retention
// window. It reproduces the state the daily purge leaves behind for a record
// nobody wrote to for longer than history.retention_days.
func (h *harness) ageOperations(recordID string) {
	h.t.Helper()
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE operations SET created_at = created_at - interval '200 days' WHERE record_id=$1",
		recordID); err != nil {
		h.t.Fatalf("age the operations of %s: %v", recordID, err)
	}
}

// ageRecord moves one record's creation time outside the retention window. The
// operation log alone is not enough: every operation of a record is at least as
// new as the record, so a fixture that ages only the operations describes a
// state the write path cannot reach (ADR-0016, 代价一). A record older than the
// window is what lets the purge remove its creation writes.
func (h *harness) ageRecord(recordID string) {
	h.t.Helper()
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE records SET created_at = created_at - interval '200 days' WHERE id=$1",
		recordID); err != nil {
		h.t.Fatalf("age the record %s: %v", recordID, err)
	}
}

// ageFieldOperations moves the operations of one cell outside the retention
// window. It reproduces the state the daily purge leaves behind for a field
// that was written once and never again while the rest of the record kept
// being written.
func (h *harness) ageFieldOperations(recordID, fieldID string) {
	h.t.Helper()
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE operations SET created_at = created_at - interval '200 days' WHERE record_id=$1 AND field_id=$2",
		recordID, fieldID); err != nil {
		h.t.Fatalf("age the operations of %s/%s: %v", recordID, fieldID, err)
	}
}

// purgeOperations runs the retention purge the daily app loop runs.
func (h *harness) purgeOperations(deleted int64) {
	h.t.Helper()
	stats, err := h.records.PurgeOperations(context.Background())
	if err != nil {
		h.t.Fatalf("purge operations: %v", err)
	}
	if stats.Deleted < deleted {
		h.t.Fatalf("purge deleted %d operations, want at least %d", stats.Deleted, deleted)
	}
}

// errorCode reports the typed error code of a write rejection.
func errorCode(err error) string {
	typed, ok := errs.As(err)
	if !ok {
		return ""
	}
	return typed.Code
}

// warningCodes lists the warning codes of a restore response.
func warningCodes(res apiResponse) []string {
	return warningValues(res, "code")
}

// warningFields lists the field IDs of the warnings of a restore response. A
// per-cell history warning names its cell: the replay skipped that cell, not
// the whole record (ADR-0016 decision 1).
func warningFields(res apiResponse) []string {
	return warningValues(res, "field_id")
}

// warningValues reads one string member of every warning entry.
func warningValues(res apiResponse, member string) []string {
	entries, _ := res.body["warnings"].([]any)
	values := make([]string, 0, len(entries))
	for _, entry := range entries {
		item, _ := entry.(map[string]any)
		value, _ := item[member].(string)
		values = append(values, value)
	}
	return values
}

// sameStrings reports whether two string lists hold the same entries, ignoring
// order: a warning list is sorted deterministically, but the assertion is about
// which warnings exist.
func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	counts := make(map[string]int, len(left))
	for _, value := range left {
		counts[value]++
	}
	for _, value := range right {
		if counts[value] == 0 {
			return false
		}
		counts[value]--
	}
	return true
}

// dropOperations removes the operation log of one record, reproducing the state
// a purge leaves when the log no longer holds its cell writes. It is what makes
// the "record created inside the window" evidence observable: the replay has to
// answer from records.created_at instead of the operations.
func (h *harness) dropOperations(recordID string) {
	h.t.Helper()
	if _, err := h.pool.Exec(context.Background(),
		"DELETE FROM operations WHERE record_id=$1", recordID); err != nil {
		h.t.Fatalf("drop the operations of %s: %v", recordID, err)
	}
}

// TestRecordRestoreKeepsCellsWhoseHistoryWasPurged is the P0 of the review: a
// record whose operations the retention purge removed has an unknown state at
// the target point, so a replay must leave it alone instead of reading
// "no retained write" as "the target value is empty".
func TestRecordRestoreKeepsCellsWhoseHistoryWasPurged(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	// A is the stale record: created and never written again. B is the record
	// that keeps the table history inside the window.
	stale := h.mustCreate(tableID, map[string]any{title.ID: "old", alpha.ID: "a"}, tenant, owner)
	fresh := h.mustCreate(tableID, map[string]any{title.ID: "new", alpha.ID: "b"}, tenant, owner)
	h.ageRecord(stale.str("id"))
	h.ageOperations(stale.str("id"))
	h.purgeOperations(2)
	if res := h.patch("/v1/tables/"+tableID+"/records/"+fresh.str("id"),
		map[string]any{"data": map[string]any{alpha.ID: "b2"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}
	target := h.maxSeq(tableID)
	before := h.operationCount(tableID)

	restored := h.post("/v1/records/"+stale.str("id")+"/history:restore",
		map[string]any{"to_seq": target}, tenant, owner)
	if restored.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", restored.status, restored.raw)
	}
	stored := h.recordData(stale.str("id"))
	if stored[alpha.ID] != "a" || stored[title.ID] != "old" {
		t.Fatalf("a replay without history cleared the record: %v", stored)
	}
	if got := restored.number("version"); got != 1 {
		t.Fatalf("version = %d, want 1: the record must not be written", got)
	}
	if got := h.operationCount(tableID); got != before {
		t.Fatalf("the restore wrote %d operations", got-before)
	}
	// Every non-empty cell of the stale record is unanswerable, so the replay
	// reports one warning per cell (ADR-0016 decision 1) and still leaves the
	// record alone.
	codes := warningCodes(restored)
	wantCodes := []string{records.RestoreHistoryIncomplete, records.RestoreHistoryIncomplete}
	if !sameStrings(codes, wantCodes) {
		t.Fatalf("warnings = %v, want two %q: %s", codes, records.RestoreHistoryIncomplete, restored.raw)
	}
	if fields := warningFields(restored); !sameStrings(fields, []string{alpha.ID, title.ID}) {
		t.Fatalf("warning fields = %v, want [%s %s]: %s", fields, alpha.ID, title.ID, restored.raw)
	}
}

// TestRecordRestoreKeepsCellsWithoutRetainedWrites is the P0 of the review, at
// field granularity: a record may keep its history inside the window through
// one field while another field's only write was purged. The record-level span
// (its oldest retained write) then read as "complete" and the replay cleared
// the field whose write was gone. A cell the retained log cannot answer for
// must leave the whole record untouched instead of being read as "empty".
func TestRecordRestoreKeepsCellsWithoutRetainedWrites(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})
	beta := h.addField(tenant, owner, tableID, data.FieldInput{Name: "乙", Type: fieldtype.Text})

	created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "old", beta.ID: "y"}, tenant, owner)
	id := created.str("id")
	// 甲 was written once, 200 days ago, and never again; 乙 and 标题 keep the
	// record's retained span inside the window, which is exactly what the
	// record-level check mistook for "the whole record is recoverable". The
	// record itself has to be old too: a record inside the window answers every
	// cell from its creation time (ADR-0016 decision 1).
	h.ageRecord(id)
	h.ageFieldOperations(id, alpha.ID)
	h.purgeOperations(1)
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{beta.ID: "y2"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}
	target := h.maxSeq(tableID)
	before := h.operationCount(tableID)

	restored := h.post("/v1/records/"+id+"/history:restore",
		map[string]any{"to_seq": target}, tenant, owner)
	if restored.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", restored.status, restored.raw)
	}
	stored := h.recordData(id)
	if stored[alpha.ID] != "old" {
		t.Fatalf("a cell without a retained write was cleared: %v", stored)
	}
	if stored[beta.ID] != "y2" || stored[title.ID] != "t" {
		t.Fatalf("the retained cells changed: %v", stored)
	}
	if got := restored.number("version"); got != 2 {
		t.Fatalf("version = %d, want 2: the record must not be written", got)
	}
	if got := h.operationCount(tableID); got != before {
		t.Fatalf("the restore wrote %d operations", got-before)
	}
	// Only 甲 is unanswerable: 乙 and 标题 have retained writes at or before the
	// target point, so they are answered and rewritten normally.
	codes := warningCodes(restored)
	if len(codes) != 1 || codes[0] != records.RestoreHistoryIncomplete {
		t.Fatalf("warnings = %v, want one %q: %s", codes, records.RestoreHistoryIncomplete, restored.raw)
	}
	if fields := warningFields(restored); !sameStrings(fields, []string{alpha.ID}) {
		t.Fatalf("warning fields = %v, want [%s]: %s", fields, alpha.ID, restored.raw)
	}
}

// TestTableRestoreSkipsRecordsWhoseHistoryWasPurged is the table-level form of
// the same rule: the plan and the execution both skip the record whose history
// is incomplete, so the summary and the job result report it as a warning
// instead of silently clearing it.
func TestTableRestoreSkipsRecordsWhoseHistoryWasPurged(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	stale := h.mustCreate(tableID, map[string]any{title.ID: "old", alpha.ID: "a"}, tenant, owner)
	fresh := h.mustCreate(tableID, map[string]any{title.ID: "new", alpha.ID: "b"}, tenant, owner)
	target := h.maxSeq(tableID)
	if res := h.patch("/v1/tables/"+tableID+"/records/"+fresh.str("id"),
		map[string]any{"data": map[string]any{alpha.ID: "b2"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}
	h.ageRecord(stale.str("id"))
	h.ageOperations(stale.str("id"))
	h.purgeOperations(2)

	plan := h.post("/v1/tables/"+tableID+"/history:restore", map[string]any{"to_seq": target}, tenant, owner)
	if plan.status != http.StatusAccepted {
		t.Fatalf("submit status = %d body %s", plan.status, plan.raw)
	}
	h.startJobs()
	job := h.waitJob(plan.str("id"), tenant, owner, func(res apiResponse) bool { return res.str("status") == "succeeded" })
	result := job.obj("result")
	if result["records_changed"] != float64(1) {
		t.Fatalf("records_changed = %v, want 1: %s", result["records_changed"], job.raw)
	}
	if result["warning_count"] != float64(2) {
		// One warning per unanswerable non-empty cell: 标题 and 甲 (ADR-0016).
		t.Fatalf("warning_count = %v, want 2: %s", result["warning_count"], job.raw)
	}
	stored := h.recordData(stale.str("id"))
	if stored[alpha.ID] != "a" || stored[title.ID] != "old" {
		t.Fatalf("a table replay without history cleared the record: %v", stored)
	}
	if got := h.recordData(fresh.str("id"))[alpha.ID]; got != "b" {
		t.Fatalf("the complete record restored %v, want b", got)
	}
}

// TestRecordRestoreClearsCellsOfARecordCreatedInsideTheWindow is the gap the
// proxy judgement could not close (ADR-0016 decision 1). A record created inside
// the retention window answers for every one of its cells from
// records.created_at alone: every write of such a record is younger than its
// creation, so none of them can have been purged, and a cell without a retained
// write at the target point is empty there. The replay therefore clears the
// record's cells instead of skipping it.
//
// The fixture drops the record's cell writes so the answer can only come from
// records.created_at; that is the evidence the decision turns on.
func TestRecordRestoreClearsCellsOfARecordCreatedInsideTheWindow(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	// The keeper holds the table window open at its creation sequence, so the
	// target point below stays a legal one.
	h.mustCreate(tableID, map[string]any{title.ID: "keep"}, tenant, owner)
	created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "a"}, tenant, owner)
	id := created.str("id")
	target := h.maxSeq(tableID)
	h.dropOperations(id)
	before := h.operationCount(tableID)

	restored := h.post("/v1/records/"+id+"/history:restore", map[string]any{"to_seq": target}, tenant, owner)
	if restored.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", restored.status, restored.raw)
	}
	stored := h.recordData(id)
	for _, field := range []data.Field{title, alpha} {
		if _, present := stored[field.ID]; present {
			t.Fatalf("field %q survived a target point it did not exist at: %v", field.Name, stored)
		}
	}
	if got := restored.number("version"); got != 2 {
		t.Fatalf("version = %d, want 2: the record must be written", got)
	}
	if got := h.operationCount(tableID); got != before+2 {
		t.Fatalf("the restore wrote %d operations, want 2", got-before)
	}
	if warnings, present := restored.body["warnings"]; present {
		t.Fatalf("clearing an answerable cell must not warn: %v", warnings)
	}
}

// TestRecordRestoreKeepsCellsWhoseOnlyRetainedWriteIsAfterTheTargetPoint is the
// dangerous direction the field-level proxy opened (ADR-0016 context): a cell
// whose only retained write is newer than the target point and whose earlier
// write the purge removed looks "covered" to a check that only asks whether some
// write exists, and the replay reads the empty target as "clear it". The exact
// per-cell judgement keeps the value and reports the cell instead.
func TestRecordRestoreKeepsCellsWhoseOnlyRetainedWriteIsAfterTheTargetPoint(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "old"}, tenant, owner)
	id := created.str("id")
	// The record and its creation writes leave the window, so the write that set
	// 甲 to "old" is gone.
	h.ageRecord(id)
	h.ageOperations(id)
	h.purgeOperations(2)
	// 标题 gets a retained write inside the window, so the record still has a
	// retained span; 甲 then gets its only retained write after the target point.
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "t2"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("title update status = %d body %s", res.status, res.raw)
	}
	target := h.maxSeq(tableID)
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{alpha.ID: "new"}, "version": 2}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("alpha update status = %d body %s", res.status, res.raw)
	}
	before := h.operationCount(tableID)

	restored := h.post("/v1/records/"+id+"/history:restore", map[string]any{"to_seq": target}, tenant, owner)
	if restored.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", restored.status, restored.raw)
	}
	stored := h.recordData(id)
	if stored[alpha.ID] != "new" {
		t.Fatalf("a cell whose only retained write is after the target point was cleared: %v", stored)
	}
	if stored[title.ID] != "t2" {
		t.Fatalf("the answered cell changed: %v", stored)
	}
	if got := restored.number("version"); got != 3 {
		t.Fatalf("version = %d, want 3: the record must not be written", got)
	}
	if got := h.operationCount(tableID); got != before {
		t.Fatalf("the restore wrote %d operations", got-before)
	}
	if fields := warningFields(restored); !sameStrings(fields, []string{alpha.ID}) {
		t.Fatalf("warning fields = %v, want [%s]: %s", fields, alpha.ID, restored.raw)
	}
}

// TestOperationsAreNeverOlderThanTheirRecord pins the invariant the cell
// judgement relies on (ADR-0016 decision 1): every operation of a record is at
// least as new as the record itself, so a record created inside the window
// cannot have lost writes to the purge. It is a write-path fact, asserted on the
// rows a normal create/update/restore cycle leaves behind.
func TestOperationsAreNeverOlderThanTheirRecord(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "a"}, tenant, owner)
	id := created.str("id")
	for version := int64(1); version <= 2; version++ {
		if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{alpha.ID: "v" + string(rune('0'+version))}, "version": version}, tenant, owner); res.status != http.StatusOK {
			t.Fatalf("update status = %d body %s", res.status, res.raw)
		}
	}
	if res := h.post("/v1/records/"+id+"/history:restore", map[string]any{"to_seq": h.maxSeq(tableID)}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", res.status, res.raw)
	}
	if got := h.countRows("SELECT count(*) FROM operations op JOIN records r ON r.id = op.record_id " +
		"WHERE op.created_at < r.created_at"); got != 0 {
		t.Fatalf("%d operations are older than their record", got)
	}
}

// TestConcurrentApplyCellClientOpReplaysInsteadOfFailing delivers one client
// operation twice at the same time. The operations log is the idempotency
// record, so both deliveries must answer with the same committed write instead
// of the second one colliding on the unique index.
func TestConcurrentApplyCellClientOpReplaysInsteadOfFailing(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)

	// Hold the table row so every delivery is in flight at the same time: they
	// all miss the fast idempotency lookup before any of them can commit, which
	// is exactly the state a retransmitted frame puts the channel in.
	lockTx, err := h.pool.Begin(context.Background())
	if err != nil {
		t.Fatalf("begin lock: %v", err)
	}
	defer func() { _ = lockTx.Rollback(context.Background()) }()
	if _, err := lockTx.Exec(context.Background(), "SELECT 1 FROM tables WHERE id=$1 FOR UPDATE", tableID); err != nil {
		t.Fatalf("lock table: %v", err)
	}

	const writers = 6
	var wg sync.WaitGroup
	results := make([]records.ApplyCellResult, writers)
	failures := make([]error, writers)
	for index := 0; index < writers; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index], failures[index] = h.records.ApplyCell(h.ctx(tenant, user), records.ApplyCellRequest{
				TableID: tableID, RecordID: record.str("id"), FieldID: title.ID,
				BaseVersion: 1, Value: "b", ClientOpID: "op-duplicate", Mode: records.CellLWW,
			})
		}(index)
	}
	time.Sleep(500 * time.Millisecond)
	if err := lockTx.Rollback(context.Background()); err != nil {
		t.Fatalf("release the table lock: %v", err)
	}
	wg.Wait()
	for index, err := range failures {
		if err != nil {
			t.Fatalf("delivery %d: %v", index, err)
		}
	}
	for index, result := range results {
		if result.Version != 2 || result.Seq != 2 || result.Value != "b" || result.PreviousValue != "a" {
			t.Fatalf("delivery %d = %+v, want the committed write", index, result)
		}
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1 AND client_op_id=$2", tableID, "op-duplicate"); got != 1 {
		t.Fatalf("client operation rows = %d, want 1", got)
	}
	if table := h.tableRow(tableID); table.Seq != 2 {
		t.Fatalf("table seq = %d, want 2", table.Seq)
	}
}

// TestBulkDryRunMatchesTheRealWrite pins the dry run to the write it previews:
// a row the real write would reject is reported by the dry run with the same
// code, and a row it would accept is not. The record-count limit is the case
// the two pipelines disagreed on: only the real write checked it.
func TestBulkDryRunMatchesTheRealWrite(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	setLimit := func(value int) {
		actor := configsvc.Actor{UserID: owner, TenantID: tenant, Scopes: []string{"tenant_admin"}}
		ctx := reqctx.WithTenantID(context.Background(), tenant)
		if _, err := h.config.SetTenantLimits(ctx, actor, tenant, map[string]int{configsvc.KeyRecordCount: value}); err != nil {
			t.Fatalf("set the record limit: %v", err)
		}
	}
	setLimit(2)
	h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, owner)
	h.mustCreate(tableID, map[string]any{title.ID: "b"}, tenant, owner)

	row := map[string]any{title.ID: "c"}
	var (
		invalid int
		dryErr  error
		served  bool
	)
	if _, err := h.records.BulkValidate(h.ctx(tenant, owner), tableID, records.BulkValidateInput{
		Rows: func() (map[string]any, bool, error) {
			if served {
				return nil, false, nil
			}
			served = true
			return row, true, nil
		},
		OnInvalid: func(_ int, err error) { invalid++; dryErr = err },
	}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	_, writeErr := h.records.CreateRecord(h.ctx(tenant, owner), tableID, records.RecordWrite{Data: row})
	if writeErr == nil {
		t.Fatalf("the real write accepted a row past limit.record_count")
	}
	if invalid != 1 || dryErr == nil {
		t.Fatalf("the dry run accepted a row the write rejects (invalid=%d)", invalid)
	}
	if got, want := errorCode(dryErr), errorCode(writeErr); got != want {
		t.Fatalf("dry run code = %q, write code = %q", got, want)
	}
	// A dry run writes nothing: the table stays at two records and its sequence
	// at the two creates.
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 2 {
		t.Fatalf("records = %d, want 2", got)
	}
	if table := h.tableRow(tableID); table.Seq != 2 {
		t.Fatalf("table seq = %d, want 2", table.Seq)
	}
}
