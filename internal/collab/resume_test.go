package collab_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/data"
)

// seedRecords creates n records in one batch so the fixture is fast.
func seedRecords(t *testing.T, h *harness, tableID, token string, fields map[string]string, n int) []string {
	t.Helper()
	records := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		cellData := map[string]any{}
		for fieldID, value := range fields {
			cellData[fieldID] = value
		}
		records = append(records, map[string]any{"data": cellData})
	}
	res := h.rest(http.MethodPost, "/v1/tables/"+tableID+"/records:batchCreate",
		map[string]any{"records": records}, token)
	if res.status != http.StatusCreated && res.status != http.StatusOK {
		t.Fatalf("batch create: %d %s", res.status, res.raw)
	}
	results, _ := res.body["results"].([]any)
	if len(results) != n {
		t.Fatalf("batch create returned %d results", len(results))
	}
	ids := make([]string, 0, n)
	for _, item := range results {
		entry, _ := item.(map[string]any)
		record, _ := entry["record"].(map[string]any)
		id, _ := record["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

// updateAll bumps every record in one batch, allocating one operation per
// record.
func updateAll(t *testing.T, h *harness, tableID, token string, ids []string, fieldID, value string) {
	t.Helper()
	items := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		items = append(items, map[string]any{"id": id, "version": 1, "data": map[string]any{fieldID: value}})
	}
	res := h.rest(http.MethodPost, "/v1/tables/"+tableID+"/records:batchUpdate",
		map[string]any{"records": items}, token)
	if res.status != http.StatusOK {
		t.Fatalf("batch update: %d %s", res.status, res.raw)
	}
}

func TestResumeReplaysTheRetainedWindowInChunks(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	ids := seedRecords(t, h, tableID, token, map[string]string{title.ID: "one"}, 600)

	first := h.dial(tableID, token)
	hello := first.hello(wait)
	since := hello.number("seq")
	first.closeNow()
	waitFor(t, func() bool { return h.collab.Connections(tenantID) == 0 })

	updateAll(t, h, tableID, token, ids, title.ID, "two")

	c := h.dial(tableID, token)
	c.hello(wait)
	c.send(map[string]any{"type": "resume", "since": since})

	var seqs []int64
	chunks := 0
	hasMore := true
	for hasMore {
		f := c.waitFor(collab.FrameOps, wait)
		chunks++
		ops, _ := f.body["ops"].([]any)
		if len(ops) > 500 {
			t.Fatalf("chunk has %d ops", len(ops))
		}
		for _, raw := range ops {
			op, _ := raw.(map[string]any)
			seqs = append(seqs, int64(op["seq"].(float64)))
		}
		hasMore, _ = f.body["has_more"].(bool)
	}
	if len(seqs) != 600 {
		t.Fatalf("resumed %d ops, want 600", len(seqs))
	}
	if chunks != 2 {
		t.Fatalf("chunks = %d, want 2 (500 + 100)", chunks)
	}
	for i, seq := range seqs {
		if want := since + int64(i) + 1; seq != want {
			t.Fatalf("seq %d at index %d, want %d", seq, i, want)
		}
	}
}

func TestResumeOutsideTheWindowFallsBackToSnapshot(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	ids := seedRecords(t, h, tableID, token, map[string]string{title.ID: "one"}, 5)

	h.setLimits(collab.Limits{ResumeMaxOps: 2, SnapshotChunkRecords: 2})
	t.Cleanup(h.clearLimits)

	first := h.dial(tableID, token)
	since := first.hello(wait).number("seq")
	first.closeNow()
	waitFor(t, func() bool { return h.collab.Connections(tenantID) == 0 })
	updateAll(t, h, tableID, token, ids, title.ID, "two")
	current := h.tableSeq(tableID)

	c := h.dial(tableID, token)
	c.hello(wait)
	c.send(map[string]any{"type": "resume", "since": since})

	required := c.waitFor(collab.FrameSnapshotRequired, wait)
	if required.number("since") != since {
		t.Fatalf("snapshot_required since = %d", required.number("since"))
	}
	if required.number("oldest_seq") != current-1 {
		t.Fatalf("oldest_seq = %d, want %d", required.number("oldest_seq"), current-1)
	}
	records := 0
	chunks := 0
	for {
		f := c.waitFor(collab.FrameSnapshot, wait)
		chunks++
		if f.number("seq") != current {
			t.Fatalf("snapshot seq = %d, want %d", f.number("seq"), current)
		}
		if f.number("chunk") != int64(chunks) {
			t.Fatalf("chunk = %d, want %d", f.number("chunk"), chunks)
		}
		if f.number("total_chunks") != 3 {
			t.Fatalf("total_chunks = %d, want 3", f.number("total_chunks"))
		}
		items, _ := f.body["records"].([]any)
		if len(items) > 2 {
			t.Fatalf("chunk returned %d rows", len(items))
		}
		records += len(items)
		if chunks == 3 {
			break
		}
	}
	if records != 5 {
		t.Fatalf("snapshot rows = %d, want 5", records)
	}
}

func TestSnapshotCarriesOnlyReadableRowsAndFields(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	secret := h.addField(tenantID, ownerID, tableID, data.FieldInput{Name: "机密", Type: "text"})
	token := h.token(tenantID, ownerID)
	// amount-like selector: use the primary title as the visible value and a
	// second text field as the hidden one, restricted to the first row.
	ids := seedRecords(t, h, tableID, token, map[string]string{title.ID: "visible", secret.ID: "hidden"}, 3)

	member := h.user(tenantID, "member")
	bindPerms := map[string][]string{
		"table":  {"read"},
		"record": {"read"},
	}
	h.bindScopedRole(tenantID, ownerID, h.appOfTable(tableID), tableID, member,
		bindPerms, nil, map[string]any{secret.ID: map[string]any{"read": false, "write": false}})

	h.setLimits(collab.Limits{ResumeMaxOps: 1, SnapshotChunkRecords: 10})
	t.Cleanup(h.clearLimits)
	seedWrites := 2
	for i := 0; i < seedWrites; i++ {
		if res := h.rest(http.MethodPatch, "/v1/tables/"+tableID+"/records/"+ids[0],
			map[string]any{"data": map[string]any{title.ID: fmt.Sprintf("visible-%d", i)}, "version": int64(i + 1)},
			token); res.status != http.StatusOK {
			t.Fatalf("patch: %d %s", res.status, res.raw)
		}
	}

	c := h.dial(tableID, h.token(tenantID, member))
	c.hello(wait)
	c.send(map[string]any{"type": "resume", "since": 0})
	c.waitFor(collab.FrameSnapshotRequired, wait)
	snapshot := c.waitFor(collab.FrameSnapshot, wait)
	records, _ := snapshot.body["records"].([]any)
	if len(records) != 3 {
		t.Fatalf("snapshot rows = %d", len(records))
	}
	for _, raw := range records {
		record, _ := raw.(map[string]any)
		cellData, _ := record["data"].(map[string]any)
		if _, present := cellData[secret.ID]; present {
			t.Fatalf("snapshot leaks a field the caller may not read: %v", cellData)
		}
		if _, present := cellData[title.ID]; !present {
			t.Fatalf("snapshot dropped a readable field: %v", cellData)
		}
		omitted, _ := record["fields_omitted"].([]any)
		if len(omitted) != 1 {
			t.Fatalf("fields_omitted = %v", record["fields_omitted"])
		}
	}
}

func TestSnapshotBaselineIsNotMovedByConcurrentWrites(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	ids := seedRecords(t, h, tableID, token, map[string]string{title.ID: "one"}, 60)

	h.setLimits(collab.Limits{ResumeMaxOps: 1, SnapshotChunkRecords: 20})
	t.Cleanup(h.clearLimits)

	c := h.dial(tableID, token)
	c.hello(wait)
	c.send(map[string]any{"type": "resume", "since": 0})
	required := c.waitFor(collab.FrameSnapshotRequired, wait)
	if required.number("oldest_seq") <= 1 {
		t.Fatalf("oldest_seq = %d", required.number("oldest_seq"))
	}
	// The first chunk proves the snapshot transaction is open. A write that
	// commits afterwards must not appear in the remaining chunks nor move the
	// baseline: the sequence and the rows come from the same snapshot.
	first := c.waitSkipping(collab.FrameSnapshot, wait, collab.FrameOpApplied, collab.FramePresence, collab.FrameCursor)
	baseline := first.number("seq")
	if res := h.rest(http.MethodPatch, "/v1/tables/"+tableID+"/records/"+ids[0],
		map[string]any{"data": map[string]any{title.ID: "concurrent"}, "version": 1}, token); res.status != http.StatusOK {
		t.Fatalf("patch: %d %s", res.status, res.raw)
	}
	afterSeq := h.tableSeq(tableID)
	if baseline >= afterSeq {
		t.Fatalf("snapshot seq %d includes the concurrent write (%d)", baseline, afterSeq)
	}
	rows := len(first.list("records"))
	for rows < 60 {
		chunk := c.waitSkipping(collab.FrameSnapshot, wait, collab.FrameOpApplied, collab.FramePresence, collab.FrameCursor)
		if chunk.number("seq") != baseline {
			t.Fatalf("chunk seq = %d, want the same baseline %d", chunk.number("seq"), baseline)
		}
		for _, raw := range chunk.list("records") {
			record, _ := raw.(map[string]any)
			cellData, _ := record["data"].(map[string]any)
			if cellData[title.ID] == "concurrent" {
				t.Fatalf("concurrent write leaked into the snapshot: %v", cellData)
			}
		}
		rows += len(chunk.list("records"))
	}
	if rows != 60 {
		t.Fatalf("snapshot rows = %d, want 60", rows)
	}
}

func TestResumeSinceAheadIsRejectedWithoutClosing(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, _ := newTable(t, h)
	c := h.dial(tableID, h.token(tenantID, ownerID))
	hello := c.hello(wait)
	c.send(map[string]any{"type": "resume", "since": hello.number("seq") + 50})
	rejected := c.waitFor(collab.FrameError, wait)
	if rejected.str("code") != collab.CodeValidation {
		t.Fatalf("error = %+v", rejected.body)
	}
	// Still usable.
	c.send(map[string]any{"type": "resume", "since": hello.number("seq")})
	ops := c.waitFor(collab.FrameOps, wait)
	if ops.number("has_more") != 0 && ops.body["has_more"] != false {
		t.Fatalf("ops = %+v", ops.body)
	}
}

// waitFor polls a condition until it holds or the deadline passes.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within 5s")
}
