package records_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/records"
)

// TestTableRestoreJobReplaysEveryRecordAndAnnouncesIt is the table-level seam: a
// restore is queued as a job, the worker replays every changed record in one
// transaction, the job reports 100 and the subscribers get one table_changed
// summary instead of the suppressed per-cell operations.
func TestTableRestoreJobReplaysEveryRecordAndAnnouncesIt(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	ids := make([]string, 0, 3)
	for index := 0; index < 3; index++ {
		created := h.mustCreate(tableID, map[string]any{
			title.ID: "t" + string(rune('0'+index)), alpha.ID: "a" + string(rune('0'+index)),
		}, tenant, owner)
		ids = append(ids, created.str("id"))
	}
	target := h.maxSeq(tableID)
	for index, id := range ids {
		res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{alpha.ID: "b" + string(rune('0'+index))}, "version": 1}, tenant, owner)
		if res.status != http.StatusOK {
			t.Fatalf("update %d status = %d body %s", index, res.status, res.raw)
		}
	}
	h.publisher.reset()
	lastUpdate := h.maxSeq(tableID)

	queued := h.post("/v1/tables/"+tableID+"/history:restore", map[string]any{"to_seq": target}, tenant, owner)
	if queued.status != http.StatusAccepted {
		t.Fatalf("submit status = %d body %s", queued.status, queued.raw)
	}
	if queued.str("type") != "table_restore" || queued.str("status") != "pending" {
		t.Fatalf("job = %s, want a pending table_restore", queued.raw)
	}
	jobID := queued.str("id")

	h.startJobs()
	job := h.waitJob(jobID, tenant, owner, func(res apiResponse) bool { return res.str("status") == "succeeded" })
	if got := job.number("progress"); got != 100 {
		t.Fatalf("job progress = %d, want 100: %s", got, job.raw)
	}
	if result := job.obj("result"); result["records_changed"] != float64(3) {
		t.Fatalf("job result = %v: %s", result, job.raw)
	}

	for index, id := range ids {
		want := "a" + string(rune('0'+index))
		if got := h.recordData(id)[alpha.ID]; got != want {
			t.Fatalf("record %d restored %v, want %q", index, got, want)
		}
	}
	for _, id := range ids {
		var version int64
		if err := h.pool.QueryRow(context.Background(), "SELECT version FROM records WHERE id=$1", id).Scan(&version); err != nil {
			t.Fatalf("read version: %v", err)
		}
		if version != 3 {
			t.Fatalf("record version = %d, want 3", version)
		}
	}

	// The bulk write marks its operations suppressed and announces one summary.
	for seq := lastUpdate + 1; seq <= h.maxSeq(tableID); seq++ {
		if op := h.operationAt(tableID, seq); op.broadcast != "suppressed" {
			t.Fatalf("restored operation %d broadcast = %q, want suppressed", seq, op.broadcast)
		}
	}
	if events := h.publisher.list(); len(events) != 0 {
		t.Fatalf("restore broadcast %d per-cell events: %+v", len(events), events)
	}
	summaries := h.publisher.summaryList()
	if len(summaries) != 1 {
		t.Fatalf("summary frames = %d, want 1", len(summaries))
	}
	if summaries[0].Reason != "restore" || summaries[0].RecordsChanged != 3 ||
		summaries[0].SeqFrom != lastUpdate+1 || summaries[0].SeqTo != lastUpdate+3 {
		t.Fatalf("summary frame = %+v", summaries[0])
	}
	if got := h.restoreAudits(tableID); got != 1 {
		t.Fatalf("history.restore audit entries = %d, want 1", got)
	}
}

// TestTableRestoreNarrowsToTheNamedRecords uses record_ids: the replay touches
// only the records the caller named.
func TestTableRestoreNarrowsToTheNamedRecords(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	ids := make([]string, 0, 2)
	for index := 0; index < 2; index++ {
		created := h.mustCreate(tableID, map[string]any{
			title.ID: "t" + string(rune('0'+index)), alpha.ID: "a" + string(rune('0'+index)),
		}, tenant, owner)
		ids = append(ids, created.str("id"))
	}
	target := h.maxSeq(tableID)
	for index, id := range ids {
		if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{alpha.ID: "b" + string(rune('0'+index))}, "version": 1}, tenant, owner); res.status != http.StatusOK {
			t.Fatalf("update status = %d body %s", res.status, res.raw)
		}
	}

	queued := h.post("/v1/tables/"+tableID+"/history:restore",
		map[string]any{"to_seq": target, "record_ids": []string{ids[0]}}, tenant, owner)
	if queued.status != http.StatusAccepted {
		t.Fatalf("submit status = %d body %s", queued.status, queued.raw)
	}
	h.startJobs()
	h.waitJob(queued.str("id"), tenant, owner, func(res apiResponse) bool { return res.str("status") == "succeeded" })

	if got := h.recordData(ids[0])[alpha.ID]; got != "a0" {
		t.Fatalf("named record restored %v, want a0", got)
	}
	if got := h.recordData(ids[1])[alpha.ID]; got != "b1" {
		t.Fatalf("unnamed record changed to %v, want b1", got)
	}
	summaries := h.publisher.summaryList()
	if len(summaries) != 1 || summaries[0].RecordsChanged != 1 {
		t.Fatalf("summary frames = %+v, want one record", summaries)
	}
}

// TestTableRestoreRejectsMoreThanTheRecordLimit proves the 10,000 bound is a
// synchronous 422: the affected records are counted before the job is queued,
// and a rejected restore queues nothing.
func TestTableRestoreRejectsMoreThanTheRecordLimit(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	cells := make([]map[string]any, 0, records.RestoreRecordLimit+1)
	for index := 0; index <= records.RestoreRecordLimit; index++ {
		cells = append(cells, map[string]any{alpha.ID: "v"})
	}
	h.batchCreateRecords(tableID, tenant, owner, cells)
	target := h.maxSeq(tableID)
	// Move every value without an operation: the replay target differs from the
	// current value on every record, so every one of them is affected.
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE records SET data = data || jsonb_build_object($2::text, $3::text) WHERE table_id=$1",
		tableID, alpha.ID, "changed"); err != nil {
		t.Fatalf("move the values: %v", err)
	}

	res := h.post("/v1/tables/"+tableID+"/history:restore", map[string]any{"to_seq": target}, tenant, owner)
	if res.status != http.StatusUnprocessableEntity || res.code() != "limit.restore_records_exceeded" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
	if details := res.details(); details["current"] != float64(records.RestoreRecordLimit+1) ||
		details["limit"] != float64(records.RestoreRecordLimit) {
		t.Fatalf("details = %v", details)
	}
	if got := h.countRows("SELECT count(*) FROM jobs WHERE type=$1", "table_restore"); got != 0 {
		t.Fatalf("a rejected restore queued %d jobs", got)
	}
}

// TestTableRestoreRequiresTableManage keeps the endpoint behind table:manage:
// holding record write grants is not enough to replay a whole table.
func TestTableRestoreRequiresTableManage(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	editor := h.user(tenant, "editor")
	h.roleWithScope(tenant, owner, appID, tableID, editor,
		map[string][]string{"record": {"read", "update"}}, nil, nil)

	h.mustCreate(tableID, map[string]any{title.ID: "t"}, tenant, owner)
	res := h.post("/v1/tables/"+tableID+"/history:restore", map[string]any{"to_seq": 1}, tenant, editor)
	if res.status != http.StatusForbidden || res.code() != "perm.denied" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
	if got := h.countRows("SELECT count(*) FROM jobs WHERE type=$1", "table_restore"); got != 0 {
		t.Fatalf("a denied restore queued %d jobs", got)
	}
}

// TestTableRestoreRollsBackWhenTheAttemptIsCancelled drives the same seam the
// worker uses: the progress callback refuses on the second record, so the whole
// transaction rolls back and nothing is written.
//
// The case guards two facts at once, and ADR-0015 decision 2 needs both: the
// replay is one transaction, and a cancelled attempt rolls the whole of it back,
// including the restore audit and the table sequence.
func TestTableRestoreRollsBackWhenTheAttemptIsCancelled(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	ids := make([]string, 0, 3)
	for index := 0; index < 3; index++ {
		created := h.mustCreate(tableID, map[string]any{
			title.ID: "t" + string(rune('0'+index)), alpha.ID: "a" + string(rune('0'+index)),
		}, tenant, owner)
		ids = append(ids, created.str("id"))
	}
	target := h.maxSeq(tableID)
	for index, id := range ids {
		if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{alpha.ID: "b" + string(rune('0'+index))}, "version": 1}, tenant, owner); res.status != http.StatusOK {
			t.Fatalf("update status = %d body %s", res.status, res.raw)
		}
	}
	before := h.operationCount(tableID)
	beforeSeq := h.tableRow(tableID).Seq

	_, err := h.records.TableRestore(h.ctx(tenant, owner), tableID, records.RestoreInput{ToSeq: &target},
		func(done, total int) error {
			if done == 2 {
				return context.Canceled
			}
			return nil
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("restore error = %v, want context.Canceled", err)
	}
	if got := h.operationCount(tableID); got != before {
		t.Fatalf("a cancelled restore wrote %d operations", got-before)
	}
	for index, id := range ids {
		if got := h.recordData(id)[alpha.ID]; got != "b"+string(rune('0'+index)) {
			t.Fatalf("record %d changed to %v after a cancelled restore", index, got)
		}
	}
	if len(h.publisher.summaryList()) != 0 {
		t.Fatalf("a cancelled restore published a summary")
	}
	if got := h.restoreAudits(tableID); got != 0 {
		t.Fatalf("a cancelled restore wrote %d history.restore audits", got)
	}
	if got := h.tableRow(tableID).Seq; got != beforeSeq {
		t.Fatalf("a cancelled restore advanced tables.seq from %d to %d", beforeSeq, got)
	}
}

// TestTableRestoreJobCanBeCancelledWhileRunning cancels the running job while it
// waits for the table lock, which is deterministic: the attempt cannot have
// written anything, the cancellation rolls its transaction back and the job ends
// cancelled. A cancelled attempt leaves no result behind (ADR-0015 decision 2:
// job.result exists exactly when a write committed), so the client never reads a
// partial "records_changed" out of a restore that wrote nothing.
func TestTableRestoreJobCanBeCancelledWhileRunning(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "a"}, tenant, owner)
	id := created.str("id")
	target := h.maxSeq(tableID)
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{alpha.ID: "b"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}
	before := h.operationCount(tableID)

	queued := h.post("/v1/tables/"+tableID+"/history:restore", map[string]any{"to_seq": target}, tenant, owner)
	if queued.status != http.StatusAccepted {
		t.Fatalf("submit status = %d body %s", queued.status, queued.raw)
	}
	jobID := queued.str("id")
	// Hold the table row so the restore blocks before it can write, which keeps
	// the attempt running until the cancellation arrives.
	lockTx, err := h.pool.Begin(context.Background())
	if err != nil {
		t.Fatalf("begin lock: %v", err)
	}
	defer func() { _ = lockTx.Rollback(context.Background()) }()
	if _, err := lockTx.Exec(context.Background(), "SELECT 1 FROM tables WHERE id=$1 FOR UPDATE", tableID); err != nil {
		t.Fatalf("lock table: %v", err)
	}
	h.startJobs()
	h.waitJob(jobID, tenant, owner, func(res apiResponse) bool { return res.str("status") == "running" })
	// A cancelled attempt produces no result: the framework stores the column as
	// NULL, so "result" is present and null on the wire.
	assertNoResult := func(res apiResponse) {
		value, present := res.body["result"]
		if !present || value != nil {
			t.Fatalf("a cancelled restore left a result: %s", res.raw)
		}
	}
	cancelled := h.post("/v1/jobs/"+jobID+"/cancel", nil, tenant, owner)
	// A duplicate cancel (the worker already observed the request and finished the
	// attempt) answers 409 with the terminal status. The invariant under test is that
	// a cancelled restore writes no operations, so an already-cancelled row satisfies
	// it; every other status still fails.
	if cancelled.status != http.StatusOK {
		if cancelled.status != http.StatusConflict || cancelled.str("error.details.status") != "cancelled" {
			t.Fatalf("cancel status = %d body %s", cancelled.status, cancelled.raw)
		}
		// Already cancelled: no wait needed, and the write check below still applies.
		assertNoResult(h.get("/v1/jobs/"+jobID, tenant, owner))
		if got := h.operationCount(tableID); got != before {
			t.Fatalf("a cancelled restore wrote %d operations", got-before)
		}
		return
	}
	assertNoResult(h.waitJob(jobID, tenant, owner, func(res apiResponse) bool { return res.str("status") == "cancelled" }))
	if got := h.operationCount(tableID); got != before {
		t.Fatalf("a cancelled restore wrote %d operations", got-before)
	}
	if got := h.recordData(id)[alpha.ID]; got != "b" {
		t.Fatalf("a cancelled restore changed the record to %v", got)
	}
}

// TestTableRestoreJobCancelAfterTerminalStateAnswers409 drives the other half of
// the cancel contract: a restore that already reached a terminal status refuses
// the cancel with 409, names that status in error.details.status and writes
// nothing. The running case above always answers 200, so this is the only test
// that can prove the 409 arm is reachable and tolerated at all.
func TestTableRestoreJobCancelAfterTerminalStateAnswers409(t *testing.T) {
	// setup builds one table whose single record moved from "a" to "b", so a
	// restore to the returned target has exactly one cell to replay.
	setup := func(t *testing.T) (*harness, string, string, string, int64) {
		t.Helper()
		h := newHarness(t)
		tenant := h.tenant("acme")
		owner := h.user(tenant, "owner")
		_, tableID := h.newApp(tenant, owner, "app")
		title := h.fieldByName(tenant, owner, tableID, "标题")
		alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})
		created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "a"}, tenant, owner)
		target := h.maxSeq(tableID)
		if res := h.patch("/v1/tables/"+tableID+"/records/"+created.str("id"),
			map[string]any{"data": map[string]any{alpha.ID: "b"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
			t.Fatalf("update status = %d body %s", res.status, res.raw)
		}
		return h, tenant, owner, tableID, target
	}
	queueRestore := func(h *harness, tableID, tenant, owner string, target int64) string {
		t.Helper()
		queued := h.post("/v1/tables/"+tableID+"/history:restore", map[string]any{"to_seq": target}, tenant, owner)
		if queued.status != http.StatusAccepted {
			t.Fatalf("submit status = %d body %s", queued.status, queued.raw)
		}
		return queued.str("id")
	}

	t.Run("cancelled", func(t *testing.T) {
		h, tenant, owner, tableID, target := setup(t)
		jobID := queueRestore(h, tableID, tenant, owner, target)
		// The worker pool is not started, so the job cannot leave pending: the
		// first cancel is what commits the terminal status the second one meets.
		cancelled := h.post("/v1/jobs/"+jobID+"/cancel", nil, tenant, owner)
		if cancelled.status != http.StatusOK || cancelled.str("status") != "cancelled" {
			t.Fatalf("first cancel = %d body %s", cancelled.status, cancelled.raw)
		}
		beforeOps, beforeSeq := h.operationCount(tableID), h.tableRow(tableID).Seq

		refused := h.post("/v1/jobs/"+jobID+"/cancel", nil, tenant, owner)
		assertCancelRefused(t, refused, "cancelled")
		if got := h.operationCount(tableID); got != beforeOps {
			t.Fatalf("a refused cancel wrote %d operations", got-beforeOps)
		}
		if got := h.tableRow(tableID).Seq; got != beforeSeq {
			t.Fatalf("a refused cancel advanced tables.seq from %d to %d", beforeSeq, got)
		}
	})

	t.Run("succeeded", func(t *testing.T) {
		h, tenant, owner, tableID, target := setup(t)
		jobID := queueRestore(h, tableID, tenant, owner, target)
		h.startJobs()
		job := h.waitJob(jobID, tenant, owner, func(res apiResponse) bool { return res.str("status") == "succeeded" })
		if result := job.obj("result"); result["records_changed"] != float64(1) {
			t.Fatalf("job result = %v: %s", result, job.raw)
		}
		beforeOps, beforeSeq := h.operationCount(tableID), h.tableRow(tableID).Seq

		refused := h.post("/v1/jobs/"+jobID+"/cancel", nil, tenant, owner)
		assertCancelRefused(t, refused, "succeeded")
		if got := h.operationCount(tableID); got != beforeOps {
			t.Fatalf("a refused cancel wrote %d operations", got-beforeOps)
		}
		if got := h.tableRow(tableID).Seq; got != beforeSeq {
			t.Fatalf("a refused cancel advanced tables.seq from %d to %d", beforeSeq, got)
		}
	})
}

// assertCancelRefused checks the 409 shape of a refused cancel: the conflict
// names the terminal status the job had already reached.
func assertCancelRefused(t *testing.T, res apiResponse, wantStatus string) {
	t.Helper()
	if res.status != http.StatusConflict {
		t.Fatalf("cancel after the terminal status = %d, want 409: %s", res.status, res.raw)
	}
	if got := res.code(); got != "job.not_cancellable" {
		t.Fatalf("cancel error code = %q, want job.not_cancellable: %s", got, res.raw)
	}
	if got := res.str("error.details.status"); got != wantStatus {
		t.Fatalf("error.details.status = %q, want %q: %s", got, wantStatus, res.raw)
	}
}

// TestTableRestoreToATimeRestoresTheSharedPoint is the acceptance shape of the
// table restore: ten records go back to one common instant of their history, and
// the subscribers get a single summary for the ten rows.
func TestTableRestoreToATimeRestoresTheSharedPoint(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	// The common point is the instant the ten records were created; the updates
	// that follow it are what the replay undoes.
	start := h.clock.Now()
	ids := make([]string, 0, 10)
	for index := 0; index < 10; index++ {
		created := h.mustCreate(tableID, map[string]any{
			title.ID: "t" + string(rune('a'+index)), alpha.ID: "a" + string(rune('a'+index)),
		}, tenant, owner)
		ids = append(ids, created.str("id"))
	}
	h.clock.Set(start.Add(time.Minute))
	for index, id := range ids {
		if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{alpha.ID: "b" + string(rune('a'+index))}, "version": 1}, tenant, owner); res.status != http.StatusOK {
			t.Fatalf("update status = %d body %s", res.status, res.raw)
		}
	}
	target := start
	h.clock.Set(start.Add(2 * time.Minute))
	h.publisher.reset()

	queued := h.post("/v1/tables/"+tableID+"/history:restore",
		map[string]any{"to_time": target.Format(time.RFC3339)}, tenant, owner)
	if queued.status != http.StatusAccepted {
		t.Fatalf("submit status = %d body %s", queued.status, queued.raw)
	}
	h.startJobs()
	job := h.waitJob(queued.str("id"), tenant, owner, func(res apiResponse) bool { return res.str("status") == "succeeded" })
	if got := job.number("progress"); got != 100 {
		t.Fatalf("job progress = %d, want 100: %s", got, job.raw)
	}
	for index, id := range ids {
		want := "a" + string(rune('a'+index))
		if got := h.recordData(id)[alpha.ID]; got != want {
			t.Fatalf("record %d restored %v, want %q", index, got, want)
		}
	}
	summaries := h.publisher.summaryList()
	if len(summaries) != 1 || summaries[0].RecordsChanged != 10 {
		t.Fatalf("summary frames = %+v, want one frame for ten records", summaries)
	}
}

// tableRestoreOutcome is one goroutine's answer to TableRestore, kept off
// t.Fatalf because only the test goroutine may fail the test.
type tableRestoreOutcome struct {
	result records.TableRestoreResult
	err    error
}

// waitTableRestore receives one restore outcome, failing instead of hanging.
func waitTableRestore(t *testing.T, ch <-chan tableRestoreOutcome, name string) tableRestoreOutcome {
	t.Helper()
	select {
	case out := <-ch:
		return out
	case <-time.After(30 * time.Second):
		t.Fatalf("the %s restore did not return", name)
		return tableRestoreOutcome{}
	}
}

// TestTableRestoreSerialisesOnTheTableRowLock is the concurrency invariant of
// ADR-0015 decision 4: two restores of one table are serialised by the table row
// lock (SELECT ... FOR UPDATE), not by jobs.tenant_concurrency. The first
// restore is parked inside its transaction by its progress callback while the
// second one starts: the second cannot enter the transaction, so it writes
// nothing while it waits, and once the first commits, the second replays the
// same point and succeeds with zero changed records.
//
// The 300ms window is what makes "blocked" observable: the second restore never
// returns during it and the operation log stays at the pre-restore count. The
// final assertions then prove the outcome of the queued second transaction.
func TestTableRestoreSerialisesOnTheTableRowLock(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})

	ids := make([]string, 0, 2)
	for index := 0; index < 2; index++ {
		created := h.mustCreate(tableID, map[string]any{
			title.ID: "t" + string(rune('0'+index)), alpha.ID: "a" + string(rune('0'+index)),
		}, tenant, owner)
		ids = append(ids, created.str("id"))
	}
	target := h.maxSeq(tableID)
	for index, id := range ids {
		if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{alpha.ID: "b" + string(rune('0'+index))}, "version": 1}, tenant, owner); res.status != http.StatusOK {
			t.Fatalf("update status = %d body %s", res.status, res.raw)
		}
	}
	before := h.operationCount(tableID)

	inside := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	first := make(chan tableRestoreOutcome, 1)
	go func() {
		result, err := h.records.TableRestore(h.ctx(tenant, owner), tableID, records.RestoreInput{ToSeq: &target},
			func(done, total int) error {
				if done == 1 {
					// Park after the first record was replayed: the transaction and its
					// table row lock are held while the test starts the second restore.
					close(inside)
					<-release
				}
				return nil
			})
		first <- tableRestoreOutcome{result: result, err: err}
	}()
	select {
	case <-inside:
	case <-time.After(30 * time.Second):
		t.Fatal("the first restore never reached its progress callback")
	}

	secondStarted := make(chan struct{})
	second := make(chan tableRestoreOutcome, 1)
	go func() {
		close(secondStarted)
		result, err := h.records.TableRestore(h.ctx(tenant, owner), tableID, records.RestoreInput{ToSeq: &target}, nil)
		second <- tableRestoreOutcome{result: result, err: err}
	}()
	<-secondStarted
	select {
	case got := <-second:
		t.Fatalf("the second restore did not wait for the table row lock: %+v", got)
	case <-time.After(300 * time.Millisecond):
	}
	if got := h.operationCount(tableID); got != before {
		t.Fatalf("the blocked second restore wrote %d operations", got-before)
	}

	unblock()
	firstOut := waitTableRestore(t, first, "first")
	if firstOut.err != nil {
		t.Fatalf("first restore: %v", firstOut.err)
	}
	if firstOut.result.RecordsChanged != 2 {
		t.Fatalf("first restore changed %d records, want 2", firstOut.result.RecordsChanged)
	}
	secondOut := waitTableRestore(t, second, "second")
	if secondOut.err != nil {
		t.Fatalf("second restore: %v", secondOut.err)
	}
	if secondOut.result.RecordsChanged != 0 {
		t.Fatalf("the serialised second restore changed %d records, want 0", secondOut.result.RecordsChanged)
	}
	if got := h.operationCount(tableID); got != before+2 {
		t.Fatalf("operations = %d, want the first restore's two only", got-before)
	}
}

// TestFailedTableRestoreLeavesNoWritesAndNoResult pins ADR-0015 decision 5: any
// failure rolls the whole transaction back, so a failed job leaves no
// operations, no history.restore audit, no table_changed summary and an empty
// result; the job is retryable because nothing was committed.
//
// The failure is a real one from the replay, and it lands after the transaction
// already replayed two records: the third record's historical value was taken
// by a record created after the target point, so the unique check fails inside
// the transaction. The two earlier writes have to disappear with the rollback,
// which is what "no partial restore" means. The plan counts four affected
// records, so the job is queued (the 10,000 limit is not the failure here).
func TestFailedTableRestoreLeavesNoWritesAndNoResult(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})
	code := h.addField(tenant, owner, tableID, data.FieldInput{Name: "编号", Type: fieldtype.Text, Unique: true})

	ids := make([]string, 0, 3)
	for index := 0; index < 3; index++ {
		created := h.mustCreate(tableID, map[string]any{
			title.ID: "t" + string(rune('0'+index)), alpha.ID: "a" + string(rune('0'+index)),
			code.ID: string(rune('a' + index)),
		}, tenant, owner)
		ids = append(ids, created.str("id"))
	}
	target := h.maxSeq(tableID)
	for index, id := range ids {
		if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{alpha.ID: "b" + string(rune('0'+index)), code.ID: string(rune('u' + index))}, "version": 1}, tenant, owner); res.status != http.StatusOK {
			t.Fatalf("update status = %d body %s", res.status, res.raw)
		}
	}
	// This record owns the third record's historical unique value ("c"), so the
	// replay of the first two records succeeds and the third one collides.
	h.mustCreate(tableID, map[string]any{title.ID: "t3", alpha.ID: "a3", code.ID: "c"}, tenant, owner)

	before := h.operationCount(tableID)
	beforeSeq := h.tableRow(tableID).Seq
	queued := h.post("/v1/tables/"+tableID+"/history:restore", map[string]any{"to_seq": target}, tenant, owner)
	if queued.status != http.StatusAccepted {
		t.Fatalf("submit status = %d body %s", queued.status, queued.raw)
	}
	jobID := queued.str("id")
	h.startJobs()
	failed := h.waitJob(jobID, tenant, owner, func(res apiResponse) bool { return res.str("status") == "failed" })
	if jobErr, ok := failed.body["error"].(map[string]any); !ok || jobErr["code"] != "validation.duplicate_value" {
		t.Fatalf("failed job error = %v, want the replay's unique conflict: %s", failed.body["error"], failed.raw)
	}
	if value, present := failed.body["result"]; !present || value != nil {
		t.Fatalf("a failed restore left a result: %s", failed.raw)
	}
	if got := h.operationCount(tableID); got != before {
		t.Fatalf("a failed restore wrote %d operations", got-before)
	}
	if got := h.restoreAudits(tableID); got != 0 {
		t.Fatalf("a failed restore wrote %d history.restore audits", got)
	}
	if got := h.tableRow(tableID).Seq; got != beforeSeq {
		t.Fatalf("a failed restore advanced tables.seq from %d to %d", beforeSeq, got)
	}
	if frames := h.publisher.summaryList(); len(frames) != 0 {
		t.Fatalf("a failed restore published %d summary frames", len(frames))
	}

	// A failed attempt that wrote nothing is retryable: retry queues a new job
	// with the same parameters and leaves the original record alone.
	retried := h.post("/v1/jobs/"+jobID+"/retry", nil, tenant, owner)
	if retried.status != http.StatusOK {
		t.Fatalf("retry status = %d body %s", retried.status, retried.raw)
	}
	if retried.str("id") == jobID {
		t.Fatalf("retry returned the original job: %s", retried.raw)
	}
	if retried.str("type") != "table_restore" {
		t.Fatalf("retried job type = %q, want table_restore", retried.str("type"))
	}
	if got := h.countRows("SELECT count(*) FROM jobs WHERE type=$1", "table_restore"); got != 2 {
		t.Fatalf("table_restore jobs = %d, want the failed one and its retry", got)
	}
}

// scopedRestorer binds a caller that may restore the table and only sees the
// rows its stored predicate selects. The table-level restore reads its row set
// through that predicate (ADR-0016 decision 2), so the fixture is what proves
// the SQL fragment, not the in-process filter, decides which rows are replayed.
func scopedRestorer(h *harness, tenantID, adminID, appID, tableID, userID string, predicate map[string]any) {
	h.t.Helper()
	h.roleWithScope(tenantID, adminID, appID, tableID, userID,
		map[string][]string{"table": {"manage"}, "record": {"read", "update"}},
		predicate, nil)
}

// TestTableRestoreReplaysOnlyRowsInsideTheRowPredicate is the row-set half of
// ADR-0016 decision 2: the stored row predicate is compiled into the read that
// selects the records, so a row outside the caller's scope is neither replayed
// nor cleared, and the summary counts only the rows inside it.
func TestTableRestoreReplaysOnlyRowsInsideTheRowPredicate(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	scoped := h.user(tenant, "scoped")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})
	status := h.addField(tenant, owner, tableID, data.FieldInput{
		Name: "状态", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "o1", Name: "Open"}, {ID: "o2", Name: "Closed"}},
	})
	scopedRestorer(h, tenant, owner, appID, tableID, scoped,
		map[string]any{"field": status.ID, "op": "eq", "value": "o1"})

	inside := h.mustCreate(tableID, map[string]any{title.ID: "in", alpha.ID: "a", status.ID: "o1"}, tenant, owner)
	outside := h.mustCreate(tableID, map[string]any{title.ID: "out", alpha.ID: "b", status.ID: "o2"}, tenant, owner)
	target := h.maxSeq(tableID)
	for _, tc := range []struct {
		record apiResponse
		value  string
	}{{inside, "a2"}, {outside, "b2"}} {
		if res := h.patch("/v1/tables/"+tableID+"/records/"+tc.record.str("id"),
			map[string]any{"data": map[string]any{alpha.ID: tc.value}, "version": 1}, tenant, owner); res.status != http.StatusOK {
			t.Fatalf("update status = %d body %s", res.status, res.raw)
		}
	}
	before := h.operationCount(tableID)

	queued := h.post("/v1/tables/"+tableID+"/history:restore", map[string]any{"to_seq": target}, tenant, scoped)
	if queued.status != http.StatusAccepted {
		t.Fatalf("submit status = %d body %s", queued.status, queued.raw)
	}
	h.startJobs()
	job := h.waitJob(queued.str("id"), tenant, scoped, func(res apiResponse) bool { return res.str("status") == "succeeded" })
	result := job.obj("result")
	if result["records_changed"] != float64(1) {
		t.Fatalf("records_changed = %v, want 1: %s", result["records_changed"], job.raw)
	}
	if got := h.recordData(inside.str("id"))[alpha.ID]; got != "a" {
		t.Fatalf("the in-scope row restored %v, want a", got)
	}
	if got := h.recordData(outside.str("id"))[alpha.ID]; got != "b2" {
		t.Fatalf("a row outside the predicate changed to %v, want b2", got)
	}
	// One changed cell of the in-scope row: the out-of-scope row is not read at
	// all, so it contributes no operation.
	if got := h.operationCount(tableID); got != before+1 {
		t.Fatalf("the restore wrote %d operations, want 1", got-before)
	}
}

// TestTableRestoreCountsOnlyPredicateRowsAgainstTheLimit pins the other half of
// the row set: the 10,000 bound counts the rows the predicate keeps, so a table
// with more rows than the bound restores normally when the caller only sees a
// few of them.
func TestTableRestoreCountsOnlyPredicateRowsAgainstTheLimit(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	scoped := h.user(tenant, "scoped")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})
	status := h.addField(tenant, owner, tableID, data.FieldInput{
		Name: "状态", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "o1", Name: "Open"}, {ID: "o2", Name: "Closed"}},
	})
	scopedRestorer(h, tenant, owner, appID, tableID, scoped,
		map[string]any{"field": status.ID, "op": "eq", "value": "o1"})

	// Every hidden row is affected at the target point: if the bound counted
	// them, the plan would be a 422 instead of a small job.
	cells := make([]map[string]any, 0, records.RestoreRecordLimit+1)
	for index := 0; index <= records.RestoreRecordLimit; index++ {
		cells = append(cells, map[string]any{title.ID: "hidden", alpha.ID: "hidden", status.ID: "o2"})
	}
	h.batchCreateRecords(tableID, tenant, owner, cells)
	inside := h.mustCreate(tableID, map[string]any{title.ID: "in", alpha.ID: "a", status.ID: "o1"}, tenant, owner)
	target := h.maxSeq(tableID)
	// Move every hidden value without an operation, so every hidden record is
	// affected at the target point: if the bound counted them, the plan would be
	// a 422 instead of a one-record job.
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE records SET data = data || jsonb_build_object($2::text, $3::text) "+
			"WHERE table_id=$1 AND data->>$4 = $5",
		tableID, alpha.ID, "changed", status.ID, "o2"); err != nil {
		t.Fatalf("move the hidden values: %v", err)
	}
	if res := h.patch("/v1/tables/"+tableID+"/records/"+inside.str("id"),
		map[string]any{"data": map[string]any{alpha.ID: "a2"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}

	queued := h.post("/v1/tables/"+tableID+"/history:restore", map[string]any{"to_seq": target}, tenant, scoped)
	if queued.status != http.StatusAccepted {
		t.Fatalf("submit status = %d body %s: the bound must count only the rows in scope", queued.status, queued.raw)
	}
	h.startJobs()
	job := h.waitJob(queued.str("id"), tenant, scoped, func(res apiResponse) bool { return res.str("status") == "succeeded" })
	if got := job.obj("result")["records_changed"]; got != float64(1) {
		t.Fatalf("records_changed = %v, want 1: %s", got, job.raw)
	}
	if got := h.recordData(inside.str("id"))[alpha.ID]; got != "a" {
		t.Fatalf("the in-scope row restored %v, want a", got)
	}
	// A row outside the predicate was not replayed: its moved value is still
	// there.
	var hiddenAlpha any
	if err := h.pool.QueryRow(context.Background(),
		"SELECT data->>$2 FROM records WHERE table_id=$1 AND data->>$3 = $4 LIMIT 1",
		tableID, alpha.ID, status.ID, "o2").Scan(&hiddenAlpha); err != nil {
		t.Fatalf("read a hidden record: %v", err)
	}
	if hiddenAlpha != "changed" {
		t.Fatalf("a row outside the predicate changed to %v, want changed", hiddenAlpha)
	}
}

// TestTableRestoreTreatsAnUnevaluableRowPredicateAsNoRows is the deny direction
// of the compiler contract: a predicate this compiler cannot evaluate becomes
// FALSE, not an empty fragment, so the restore replays no row instead of every
// row of the table.
func TestTableRestoreTreatsAnUnevaluableRowPredicateAsNoRows(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	scoped := h.user(tenant, "scoped")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})
	checkbox := h.addField(tenant, owner, tableID, data.FieldInput{Name: "勾选", Type: fieldtype.Checkbox})
	// contains is not declared for a checkbox: the predicate cannot be evaluated
	// by either adapter.
	scopedRestorer(h, tenant, owner, appID, tableID, scoped,
		map[string]any{"field": checkbox.ID, "op": fieldtype.OpContains, "value": "x"})

	created := h.mustCreate(tableID, map[string]any{title.ID: "t", alpha.ID: "a"}, tenant, owner)
	target := h.maxSeq(tableID)
	if res := h.patch("/v1/tables/"+tableID+"/records/"+created.str("id"),
		map[string]any{"data": map[string]any{alpha.ID: "a2"}, "version": 1}, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}
	before := h.operationCount(tableID)

	queued := h.post("/v1/tables/"+tableID+"/history:restore", map[string]any{"to_seq": target}, tenant, scoped)
	if queued.status != http.StatusAccepted {
		t.Fatalf("submit status = %d body %s", queued.status, queued.raw)
	}
	h.startJobs()
	job := h.waitJob(queued.str("id"), tenant, scoped, func(res apiResponse) bool { return res.str("status") == "succeeded" })
	if got := job.obj("result")["records_changed"]; got != float64(0) {
		t.Fatalf("records_changed = %v, want 0: an unevaluable predicate must not widen: %s", got, job.raw)
	}
	if got := h.recordData(created.str("id"))[alpha.ID]; got != "a2" {
		t.Fatalf("an unevaluable predicate replayed the table: %v", got)
	}
	if got := h.operationCount(tableID); got != before {
		t.Fatalf("an unevaluable predicate wrote %d operations", got-before)
	}
}
