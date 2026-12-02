package records_test

import (
	"context"
	"errors"
	"net/http"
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
}

// TestTableRestoreJobCanBeCancelledWhileRunning cancels the running job while it
// waits for the table lock, which is deterministic: the attempt cannot have
// written anything, the cancellation rolls its transaction back and the job ends
// cancelled.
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
		if got := h.operationCount(tableID); got != before {
			t.Fatalf("a cancelled restore wrote %d operations", got-before)
		}
		return
	}
	h.waitJob(jobID, tenant, owner, func(res apiResponse) bool { return res.str("status") == "cancelled" })
	if got := h.operationCount(tableID); got != before {
		t.Fatalf("a cancelled restore wrote %d operations", got-before)
	}
	if got := h.recordData(id)[alpha.ID]; got != "b" {
		t.Fatalf("a cancelled restore changed the record to %v", got)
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
