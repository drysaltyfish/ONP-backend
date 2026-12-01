package search_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/search"
)

// setModel writes the stored search model of the fixture tenant, which is how an
// upgrade (another tokenizer, another dictionary) looks to the service.
func (h *harness) setModel(value string) {
	h.t.Helper()
	ctx := h.ctx(h.admin)
	_, err := h.stack.Runtime.Config.SetTenant(ctx, configsvc.Actor{
		UserID: h.admin, TenantID: h.tenant, Scopes: []string{"tenant_admin"},
	}, h.tenant, []configsvc.Item{{Key: configsvc.KeySearchModel, Value: rawJSON(value)}})
	if err != nil {
		h.t.Fatalf("store search model: %v", err)
	}
}

// storedModel reads the stored search model through the same snapshot the gate
// uses.
func (h *harness) storedModel() string {
	return h.stack.Runtime.Config.Snapshot(h.tenant).String(configsvc.KeySearchModel)
}

// rawJSON renders one string as a jsonb value.
func rawJSON(value string) []byte {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

// startJobs launches the worker pool; the test composition does not start the
// background loops, which is what makes a job deterministic.
func (h *harness) startJobs() {
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(cancel)
	h.stack.Runtime.Jobs.Start(ctx)
}

// submitReindex calls the administrative endpoint as a platform administrator.
func (h *harness) submitReindex() apiResponse {
	h.t.Helper()
	return h.do(apiRequest{method: http.MethodPost, path: "/v1/admin/search:reindex",
		body: map[string]any{"tenant_id": h.tenant}, user: h.admin, scopes: "platform_admin"})
}

// waitJob polls one job until it reaches a terminal status.
func (h *harness) waitJob(jobID string) map[string]any {
	h.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		res := h.do(apiRequest{method: http.MethodGet, path: "/v1/jobs/" + jobID,
			user: h.admin, scopes: "platform_admin"})
		if res.status != http.StatusOK {
			h.t.Fatalf("read job = %d %s", res.status, res.raw)
		}
		status, _ := res.body["status"].(string)
		switch status {
		case "succeeded":
			return res.body
		case "failed", "cancelled", "expired":
			h.t.Fatalf("job %s = %s: %s", jobID, status, res.raw)
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.t.Fatalf("job %s did not finish in time", jobID)
	return nil
}

// TestReindexRebuildsAStaleIndex walks the documented upgrade path: a stored
// model that differs from the running one refuses the search with 409, the
// administrative endpoint queues the rebuild, and the rebuilt index answers with
// every record again.
func TestReindexRebuildsAStaleIndex(t *testing.T) {
	h := newHarness(t)
	hit := h.record(map[string]any{"title": "网协维枢项目", "notes": "网协维枢报销流程"})
	h.setModel("gse/0.0.0+dict/0000000000000000+rules/0")

	stale := h.search("网协维枢", h.admin)
	if stale.status != http.StatusConflict || stale.code() != "search.reindex_required" {
		t.Fatalf("stale search = %d %s, want 409 search.reindex_required", stale.status, stale.raw)
	}

	h.startJobs()
	queued := h.submitReindex()
	if queued.status != http.StatusAccepted {
		t.Fatalf("reindex = %d %s", queued.status, queued.raw)
	}
	jobID, _ := queued.body["id"].(string)
	if jobType, _ := queued.body["type"].(string); jobType != "search_reindex" {
		t.Fatalf("job type = %v, want search_reindex", queued.body["type"])
	}
	h.waitJob(jobID)

	if got := h.storedModel(); got != h.stack.Runtime.Search.Model() {
		t.Fatalf("stored model = %q, want the running model %q", got, h.stack.Runtime.Search.Model())
	}
	rebuilt := h.search("网协维枢", h.admin)
	if rebuilt.status != http.StatusOK {
		t.Fatalf("rebuilt search = %d %s", rebuilt.status, rebuilt.raw)
	}
	if ids := recordIDs(rebuilt); len(ids) != 1 || ids[0] != hit.ID {
		t.Fatalf("rebuilt items = %v, want %s: %s", ids, hit.ID, rebuilt.raw)
	}
}

// TestSearchIsRefusedWhileTheIndexIsRebuilding observes the 409 from inside a
// rebuild: the marker is stored before the first row is written, so a search
// that runs concurrently is refused instead of reading a half-built index.
func TestSearchIsRefusedWhileTheIndexIsRebuilding(t *testing.T) {
	h := newHarness(t)
	h.record(map[string]any{"title": "报销记录", "notes": "报销流程"})
	during := 0
	progress := func(percent int, phase string) error {
		if during == 0 {
			during = h.search("报销", h.admin).status
		}
		return nil
	}
	if _, err := h.stack.Runtime.Search.Reindex(h.ctx(h.admin), h.tenant, h.admin, "test", progress); err != nil {
		t.Fatalf("reindex: %v", err)
	}
	if during != http.StatusConflict {
		t.Fatalf("search during a rebuild = %d, want 409", during)
	}
	if ids := recordIDs(h.search("报销", h.admin)); len(ids) != 1 {
		t.Fatalf("search after the rebuild = %v", ids)
	}
}

// TestReindexIsIdempotentAndReentrant pins the operational promise: running the
// rebuild twice writes the same rows, and a repeated trigger returns a job that
// finishes with the same searchable state.
func TestReindexIsIdempotentAndReentrant(t *testing.T) {
	h := newHarness(t)
	h.record(map[string]any{"title": "网协维枢", "notes": "报销流程说明"})
	ctx := h.ctx(h.admin)
	first, err := h.stack.Runtime.Search.Reindex(ctx, h.tenant, h.admin, "test", nil)
	if err != nil {
		t.Fatalf("first rebuild: %v", err)
	}
	want := recordIDs(h.search("网协维枢", h.admin))
	if len(want) != 1 {
		t.Fatalf("first rebuild left %v", want)
	}
	rowsAfterFirst := h.recordSearchRows()
	second, err := h.stack.Runtime.Search.Reindex(ctx, h.tenant, h.admin, "test", nil)
	if err != nil {
		t.Fatalf("second rebuild: %v", err)
	}
	if first.Model != second.Model || first.Records != second.Records {
		t.Fatalf("rebuilds disagree: %+v vs %+v", first, second)
	}
	if got := h.recordSearchRows(); got != rowsAfterFirst {
		t.Fatalf("a rebuild duplicated index rows: %d -> %d", rowsAfterFirst, got)
	}
	if got := recordIDs(h.search("网协维枢", h.admin)); len(got) != 1 || got[0] != want[0] {
		t.Fatalf("second rebuild changed the result: %v", got)
	}
}

// recordSearchRows counts the derived index rows of the fixture table.
func (h *harness) recordSearchRows() int {
	h.t.Helper()
	var rows int
	if err := h.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM record_search WHERE table_id=$1", h.table).Scan(&rows); err != nil {
		h.t.Fatalf("count index rows: %v", err)
	}
	return rows
}

// TestAStaleIndexQueuesTheRebuildByItself keeps the automatic half of the
// contract: the first search of a stale tenant refuses the answer and makes sure
// a rebuild is waiting for a worker.
func TestAStaleIndexQueuesTheRebuildByItself(t *testing.T) {
	h := newHarness(t)
	h.record(map[string]any{"title": "网协维枢", "notes": "报销流程"})
	h.setModel("gse/0.0.0+dict/0000000000000000+rules/0")
	if res := h.search("网协维枢", h.admin); res.status != http.StatusConflict {
		t.Fatalf("stale search = %d %s", res.status, res.raw)
	}
	if queued := h.pendingReindexJobs(); queued == 0 {
		t.Fatalf("a stale search queued no rebuild job")
	}
}

// TestStartupCheckQueuesEveryStaleTenant pins the composition self check: a
// tenant whose stored model differs from the running one gets a rebuild job
// without anyone searching first.
func TestStartupCheckQueuesEveryStaleTenant(t *testing.T) {
	h := newHarness(t)
	h.record(map[string]any{"title": "网协维枢", "notes": "报销流程"})
	h.setModel("gse/0.0.0+dict/0000000000000000+rules/0")
	if err := h.stack.Runtime.Search.StartupCheck(context.Background()); err != nil {
		t.Fatalf("startup check: %v", err)
	}
	if queued := h.pendingReindexJobs(); queued == 0 {
		t.Fatalf("the startup check queued no rebuild job")
	}
}

// pendingReindexJobs counts the pending rebuild jobs of the fixture tenant.
func (h *harness) pendingReindexJobs() int {
	h.t.Helper()
	var jobs int
	if err := h.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM jobs WHERE tenant_id=$1 AND type='search_reindex' AND status='pending'",
		h.tenant).Scan(&jobs); err != nil {
		h.t.Fatalf("count rebuild jobs: %v", err)
	}
	return jobs
}

// TestReindexRequiresAPlatformAdministrator keeps the administrative endpoint
// closed to a tenant administrator.
func TestReindexRequiresAPlatformAdministrator(t *testing.T) {
	h := newHarness(t)
	res := h.do(apiRequest{method: http.MethodPost, path: "/v1/admin/search:reindex",
		body: map[string]any{"tenant_id": h.tenant}, user: h.admin, scopes: "tenant_admin"})
	if res.status != http.StatusForbidden || res.code() != "scope.insufficient" {
		t.Fatalf("tenant administrator reindex = %d %s, want 403 scope.insufficient", res.status, res.raw)
	}
}

// TestARebuildKeepsAConcurrentWriteSearchable pins the isolation of a rebuild
// against the write path: a record written while the rebuild walks the table
// must keep the tokens of the value the write committed. The rebuild reads a
// batch and then writes it; a write that commits in that window used to be
// overwritten by the tokens of the value the rebuild had read before it, so the
// index silently went back to the old value although the write succeeded.
//
// The interleaving is forced instead of timed: the test holds the row lock of
// the record the concurrent write targets, waits for the write path to queue on
// it (which is after the table lock the rebuild batches also need), starts the
// rebuild, waits for it to queue behind the write, and only then releases the
// row. The write therefore commits between the read and the write of the batch.
func TestARebuildKeepsAConcurrentWriteSearchable(t *testing.T) {
	h := newHarness(t)
	h.record(map[string]any{"title": "旁支行", "notes": "旁支词条"})
	victim := h.record(map[string]any{"title": "受害行", "notes": "旧词条"})

	held, err := h.pool.Begin(context.Background())
	if err != nil {
		t.Fatalf("begin the held transaction: %v", err)
	}
	defer func() { _ = held.Rollback(context.Background()) }()
	if _, err := held.Exec(context.Background(), "SELECT 1 FROM records WHERE id=$1 FOR UPDATE", victim.ID); err != nil {
		t.Fatalf("hold the row of the victim: %v", err)
	}

	written := make(chan error, 1)
	go func() {
		_, err := h.stack.Runtime.Records.UpdateRecord(h.ctx(h.admin), h.table, victim.ID,
			records.RecordWrite{Data: h.dataOf(map[string]any{"title": "受害行", "notes": "新词条"}), Version: &victim.Version})
		written <- err
	}()
	h.waitForLockWaiters(t, 1)

	rebuilt := make(chan error, 1)
	go func() {
		_, err := h.stack.Runtime.Search.Reindex(h.ctx(h.admin), h.tenant, h.admin, "test", nil)
		rebuilt <- err
	}()
	h.waitForLockWaiters(t, 2)

	if err := held.Rollback(context.Background()); err != nil {
		t.Fatalf("release the held row: %v", err)
	}
	if err := <-written; err != nil {
		t.Fatalf("the concurrent write failed: %v", err)
	}
	if err := <-rebuilt; err != nil {
		t.Fatalf("reindex: %v", err)
	}

	if ids := recordIDs(h.search("新词条", h.admin)); len(ids) != 1 || ids[0] != victim.ID {
		t.Fatalf("the rebuild dropped the concurrent write: search = %v, want %s", ids, victim.ID)
	}
	if stale := recordIDs(h.search("旧词条", h.admin)); len(stale) != 0 {
		t.Fatalf("the rebuild kept the value it read before the write: %v", stale)
	}
}

// waitForLockWaiters waits until at least want backends of the test database
// wait for a row or table lock.
func (h *harness) waitForLockWaiters(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := h.pool.QueryRow(context.Background(),
			"SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() "+
				"AND wait_event_type = 'Lock' AND pid <> pg_backend_pid()").Scan(&waiting); err != nil {
			t.Fatalf("count waiting backends: %v", err)
		}
		if waiting >= want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("fewer than %d backends waited for a lock", want)
}

// TestARebuildIndexesARecordWrittenBehindTheCursor covers the other drift of the
// rebuild: the walk pages by id, so a record that becomes visible behind the
// cursor after the walk passed it is never indexed, yet the rebuild declares the
// index current. The write here does not go through the record write path (an
// import or a backfill can commit a historical id), so only the rebuild can pick
// it up: the rebuild replays the rows written after its watermark.
func TestARebuildIndexesARecordWrittenBehindTheCursor(t *testing.T) {
	h := newHarness(t)
	h.record(map[string]any{"title": "网协维枢", "notes": "报销流程"})
	const behind = "00000000000000000000000000"
	injected := false
	// "indexing" is the per-page report of the walk; the fixture table is the
	// only one with records, so the first page report is this table's.
	progress := func(percent int, phase string) error {
		if injected || phase != "indexing" {
			return nil
		}
		injected = true
		data := map[string]any{h.title: "后到行", h.notes: "后到词条"}
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		_, err = h.pool.Exec(context.Background(),
			"INSERT INTO records (id, tenant_id, table_id, data, version, created_at, updated_at) "+
				"VALUES ($1,$2,$3,$4::jsonb,1,$5,$5)",
			behind, h.tenant, h.table, raw, h.clock.Now())
		return err
	}
	if _, err := h.stack.Runtime.Search.Reindex(h.ctx(h.admin), h.tenant, h.admin, "test", progress); err != nil {
		t.Fatalf("reindex: %v", err)
	}
	if !injected {
		t.Fatalf("the rebuild never reported a page, so the fixture did not run")
	}
	res := h.search("后到词条", h.admin)
	if ids := recordIDs(res); len(ids) != 1 || ids[0] != behind {
		t.Fatalf("search of a record behind the cursor = %v, want %s: %s", ids, behind, res.raw)
	}
}

// TestARebuildKeepsTheModelPendingWhenTheIndexIsIncomplete pins the last-resort
// guard of the rebuild: the model is set to the running one only when the
// rebuilt index has no gap. A row that loses its index rows after the walk read
// the table cannot be repaired by the rebuild any more, so the rebuild must
// report the gap, keep the rebuild marker (searches stay 409) and say how many
// records are missing.
func TestARebuildKeepsTheModelPendingWhenTheIndexIsIncomplete(t *testing.T) {
	h := newHarness(t)
	hit := h.record(map[string]any{"title": "网协维枢", "notes": "报销流程"})
	injected := false
	progress := func(percent int, phase string) error {
		if injected || !strings.HasPrefix(phase, "verifying") {
			return nil
		}
		injected = true
		_, err := h.pool.Exec(context.Background(),
			"DELETE FROM record_search WHERE table_id=$1 AND record_id=$2", h.table, hit.ID)
		return err
	}
	if _, err := h.stack.Runtime.Search.Reindex(h.ctx(h.admin), h.tenant, h.admin, "test", progress); err == nil {
		t.Fatalf("the rebuild reported success although a record lost its index rows")
	}
	if got := h.storedModel(); got != search.RebuildMarker {
		t.Fatalf("stored model = %q, want the rebuild marker %q", got, search.RebuildMarker)
	}
	if res := h.search("报销", h.admin); res.status != http.StatusConflict || res.code() != "search.reindex_required" {
		t.Fatalf("search of an incomplete rebuild = %d %s, want 409 search.reindex_required", res.status, res.raw)
	}
	if logged := h.logs.String(); !strings.Contains(logged, "missing") {
		t.Fatalf("the failed rebuild logged no gap count: %s", logged)
	}
}
