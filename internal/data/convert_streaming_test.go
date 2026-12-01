package data_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// Ticket 14: a field type change must not load the whole table into memory.
// The fixtures below are deliberately large enough that a whole-table load is
// visible in the heap, while the batch size stays configurable so the number of
// batches is exact.
const (
	// streamingConversionRows is the ticket target: 50,000 stored values.
	streamingConversionRows = 50_000
	// streamingBatch mirrors the registered default of limit.convert_batch.
	// The row count is an exact multiple of it, so the batch count is exact.
	streamingBatch = 1_000
)

// streamingHeapBudget is far above one batch of long values and far below the
// stored text of the whole field (50,000 * 1 KiB = ~50 MiB), so the assertion
// fails when an implementation reads the table in one piece.
const streamingHeapBudget = 32 << 20

func seedConversionRows(t *testing.T, h *harness, tenantID, tableID, fieldID string, rows int) {
	t.Helper()
	// Two long labels keep the generated option list small while every stored
	// value is about a kilobyte, so a whole-table load has a measurable size.
	high := strings.Repeat("高", 512)
	low := strings.Repeat("低", 512)
	_, err := h.pool.Exec(context.Background(), `INSERT INTO records
		(id, tenant_id, table_id, data, version, created_at, updated_at)
		SELECT 'bulk-' || lpad(g::text, 6, '0'), $1, $2,
		       jsonb_build_object($3::text, CASE WHEN g % 2 = 0 THEN $4::text ELSE $5::text END),
		       1, now(), now()
		FROM generate_series(1, $6) AS g`, tenantID, tableID, fieldID, high, low, rows)
	if err != nil {
		t.Fatalf("seed %d conversion rows: %v", rows, err)
	}
}

// The conversion streams the stored values through bounded batches: the heap
// peak stays far below the stored text, and every batch reports its progress.
// Before ticket 14 the implementation read the whole field into memory and the
// heap assertion failed; the progress records did not exist at all.
func TestTypeConversionStreamsBatchesWithinMemoryBudget(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "备注", "type": "text"})
	fieldID := created.str("id")
	seedConversionRows(t, h, tenantID, tableID, fieldID, streamingConversionRows)

	// The conversion service is rebuilt on the assembled graph only to capture
	// its progress log; the conversion implementation is the production one.
	logs := &bytes.Buffer{}
	// seam: 用例要一份带独立 logger 的 data 服务来断言分批进度，Stack 只给完整图
	svc, err := data.New(data.Deps{
		Pool: h.pool, Clock: h.clock, Policy: h.policy, Config: h.config,
		Registry: h.svc.Registry(), Hooks: h.hooks,
		Log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
	})
	if err != nil {
		t.Fatalf("data service: %v", err)
	}

	// Aggressive collection makes a whole-table load stand out from the
	// per-batch garbage; the budget itself is generous.
	previousGC := debug.SetGCPercent(20)
	t.Cleanup(func() { debug.SetGCPercent(previousGC) })
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	peak.Store(base.HeapAlloc)
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			default:
			}
			var current runtime.MemStats
			runtime.ReadMemStats(&current)
			for {
				old := peak.Load()
				if current.HeapAlloc <= old || peak.CompareAndSwap(old, current.HeapAlloc) {
					break
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()
	converted, err := func() (fieldtype.Type, error) {
		target := fieldtype.SingleSelect
		field, err := svc.UpdateField(h.as(tenantID, alice), tableID, fieldID, data.FieldPatch{Type: &target})
		return field.Type, err
	}()
	close(stop)
	<-sampled
	if err != nil {
		t.Fatalf("streamed conversion: %v", err)
	}
	if converted != fieldtype.SingleSelect {
		t.Fatalf("field type = %q, want single_select", converted)
	}

	growth := int64(peak.Load()) - int64(base.HeapAlloc)
	if growth > streamingHeapBudget {
		t.Fatalf("conversion heap peak grew %d bytes, want <= %d: the stored values are not read in batches",
			growth, streamingHeapBudget)
	}

	// Every value was rewritten to an option id; the long labels are gone.
	if got := h.countRows(t, "SELECT count(*) FROM records WHERE table_id=$1 AND length(data->>$2) > 100", tableID, fieldID); got != 0 {
		t.Fatalf("records still holding long text = %d, want 0", got)
	}
	if got := h.countRows(t, "SELECT count(*) FROM records WHERE table_id=$1", tableID); got != streamingConversionRows {
		t.Fatalf("records = %d, want %d", got, streamingConversionRows)
	}

	// One progress record per batch: 50,000 rows at the default 1,000 rows per
	// batch.
	progress := strings.Count(logs.String(), "field conversion batch")
	if want := streamingConversionRows / streamingBatch; progress != want {
		t.Fatalf("batch progress records = %d, want %d (configured limit.convert_batch=%d)\n%s",
			progress, want, streamingBatch, logs.String())
	}
	if !strings.Contains(logs.String(), "converted=50000") {
		t.Fatalf("last batch progress does not report the converted total:\n%s", logs.String())
	}
}

// Over the row cap the request is refused before any value is touched, and the
// error points at the asynchronous conversion path.
func TestTypeConversionAboveRowLimitIsRefusedBeforeWriting(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "备注", "type": "text"})
	fieldID := created.str("id")
	records := make([]string, 0, 11)
	for index := 0; index < 11; index++ {
		records = append(records, h.record(tableID, tenantID, fmt.Sprintf(`{"%s":"值%d"}`, fieldID, index)))
	}
	h.raiseGlobalLimits(t, map[string]int{"limit.convert_rows": 10})

	res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"type": "single_select"}, tenantID, alice)
	if res.status != http.StatusUnprocessableEntity || res.code() != "limit.convert_rows_exceeded" {
		t.Fatalf("over-limit conversion = %d %s, want 422 limit.convert_rows_exceeded", res.status, res.raw)
	}
	details := res.details()
	if details["resource"] != "limit.convert_rows" || details["current"] != float64(11) || details["limit"] != float64(10) {
		t.Fatalf("over-limit details = %v", details)
	}
	if !strings.Contains(strings.ToLower(string(res.raw)), "async") {
		t.Fatalf("over-limit error does not point at the async path: %s", res.raw)
	}

	// Nothing was converted: the definition, the stored values and the audit log
	// are untouched.
	current := fieldByName(h.get("/v1/tables/"+tableID+"/fields", tenantID, alice).items(), "备注")
	if current["type"] != "text" {
		t.Fatalf("field type after refusal = %v, want text", current["type"])
	}
	for index, recordID := range records {
		if got := h.recordData(t, recordID)[fieldID]; got != fmt.Sprintf("值%d", index) {
			t.Fatalf("record %d after refusal = %v", index, got)
		}
	}
	if got := h.auditCount(t, "field.convert"); got != 0 {
		t.Fatalf("refused conversion audit rows = %d, want 0", got)
	}
}

// A failure halfway through the conversion (the option cap is reached by a later
// batch) must restore the type and every already-converted value.
func TestTypeConversionFailureMidwayRollsBackEveryBatch(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "优先级", "type": "text"})
	fieldID := created.str("id")
	records := make([]string, 0, 3)
	labels := []string{"高", "中", "低"}
	for _, label := range labels {
		records = append(records, h.record(tableID, tenantID, fmt.Sprintf(`{"%s":%q}`, fieldID, label)))
	}
	// One row per batch plus an option cap of one: the first batch converts and
	// the second one hits the cap.
	h.raiseGlobalLimits(t, map[string]int{"limit.convert_batch": 1, "limit.option_count": 1})

	res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"type": "single_select"}, tenantID, alice)
	if res.status != http.StatusUnprocessableEntity || res.code() != "limit.option_count_exceeded" {
		t.Fatalf("midway conversion failure = %d %s, want 422 limit.option_count_exceeded", res.status, res.raw)
	}
	current := fieldByName(h.get("/v1/tables/"+tableID+"/fields", tenantID, alice).items(), "优先级")
	if current["type"] != "text" {
		t.Fatalf("field type after midway failure = %v, want text", current["type"])
	}
	for index, recordID := range records {
		if got := h.recordData(t, recordID)[fieldID]; got != labels[index] {
			t.Fatalf("record %d after midway failure = %v, want %q", index, got, labels[index])
		}
	}
	if got := h.auditCount(t, "field.convert"); got != 0 {
		t.Fatalf("failed conversion audit rows = %d, want 0", got)
	}
}

// A failure after the conversion batches ran (here the audit write fails) must
// also leave the original type and values in place.
func TestTypeConversionRollsBackWhenTheAuditWriteFails(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "级别", "type": "text"})
	fieldID := created.str("id")
	records := make([]string, 0, 5)
	labels := []string{"一", "二", "三", "四", "五"}
	for _, label := range labels {
		records = append(records, h.record(tableID, tenantID, fmt.Sprintf(`{"%s":%q}`, fieldID, label)))
	}
	h.raiseGlobalLimits(t, map[string]int{"limit.convert_batch": 2})
	h.failAudit(true)
	res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"type": "single_select"}, tenantID, alice)
	h.failAudit(false)
	if res.status != http.StatusInternalServerError {
		t.Fatalf("conversion with a failing audit sink = %d %s", res.status, res.raw)
	}
	current := fieldByName(h.get("/v1/tables/"+tableID+"/fields", tenantID, alice).items(), "级别")
	if current["type"] != "text" {
		t.Fatalf("field type after audit failure = %v, want text", current["type"])
	}
	for index, recordID := range records {
		if got := h.recordData(t, recordID)[fieldID]; got != labels[index] {
			t.Fatalf("record %d after audit failure = %v, want %q", index, got, labels[index])
		}
	}
	if got := h.auditCount(t, "field.convert"); got != 0 {
		t.Fatalf("rolled-back conversion audit rows = %d, want 0", got)
	}
}
