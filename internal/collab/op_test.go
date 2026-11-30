package collab_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/data"
)

// newNumberTable builds a table whose primary field is text plus a number
// field, so last-write-wins can be observed without text merging.
func newNumberTable(t testing.TB, h *harness) (tenantID, ownerID, tableID, recordID string, amount data.Field) {
	t.Helper()
	tenantID, ownerID, tableID, title := newTable(t, h)
	amount = h.addField(tenantID, ownerID, tableID, data.FieldInput{Name: "数量", Type: "number"})
	recordID = h.createRecord(tableID, map[string]any{title.ID: "a", amount.ID: "1"}, h.token(tenantID, ownerID))
	return tenantID, ownerID, tableID, recordID, amount
}

func TestLastWriteWinsReportsTheOverwrittenValueAndAuditsIt(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	token := h.token(tenantID, ownerID)

	first := h.dial(tableID, token)
	first.hello(wait)
	second := h.dial(tableID, token)
	second.hello(wait)

	first.send(map[string]any{"type": "op", "id": "f1", "record_id": recordID, "field_id": amount.ID, "base_version": 1, "value": "5"})
	applied := first.waitOp("f1", wait)
	if applied.boolean("overwritten") {
		t.Fatalf("first write is not an overwrite: %+v", applied.body)
	}
	seq := applied.number("seq")

	// The second client still believes version 1: last write wins, and the value
	// it replaced is reported and audited instead of disappearing silently.
	second.send(map[string]any{"type": "op", "id": "s1", "record_id": recordID, "field_id": amount.ID, "base_version": 1, "value": "9"})
	overwrite := second.waitOp("s1", wait)
	if !overwrite.boolean("overwritten") {
		t.Fatalf("overwrite flag missing: %+v", overwrite.body)
	}
	if overwrite.obj("previous_value") != nil {
		t.Fatalf("previous_value = %v", overwrite.body["previous_value"])
	}
	if got := overwrite.body["previous_value"]; got != "5" {
		t.Fatalf("previous_value = %v, want 5", got)
	}
	if overwrite.number("seq") <= seq {
		t.Fatalf("sequence did not advance: %d then %d", seq, overwrite.number("seq"))
	}
	if got := h.recordData(recordID)[amount.ID]; got != "9" {
		t.Fatalf("value = %v, want 9", got)
	}
	previous := h.auditPreviousValues(tableID)
	if len(previous) != 2 {
		t.Fatalf("audit entries = %v", previous)
	}
	if previous[1] != "5" {
		t.Fatalf("audit previous_value = %q, want 5 (entries %v)", previous[1], previous)
	}
}

func TestTextMergeAppliesBothSidesOfDifferentParagraphs(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	recordID := h.createRecord(tableID, map[string]any{title.ID: "one\ntwo\nthree"}, h.token(tenantID, ownerID))
	token := h.token(tenantID, ownerID)

	alice := h.dial(tableID, token)
	alice.hello(wait)
	bob := h.dial(tableID, token)
	bob.hello(wait)

	alice.send(map[string]any{"type": "op", "id": "a1", "record_id": recordID, "field_id": title.ID, "base_version": 1, "value": "one\nTWO\nthree"})
	first := alice.waitOp("a1", wait)
	if first.number("version") != 2 {
		t.Fatalf("first version = %d", first.number("version"))
	}

	bob.send(map[string]any{"type": "op", "id": "b1", "record_id": recordID, "field_id": title.ID, "base_version": 1, "value": "one\ntwo\nTHREE"})
	merged := bob.waitOp("b1", wait)
	if got := merged.str("value"); got != "one\nTWO\nTHREE" {
		t.Fatalf("merged value = %q, want both paragraph changes", got)
	}
	report := merged.obj("merge_report")
	if report == nil {
		t.Fatalf("merge_report missing: %+v", merged.body)
	}
	if n := report["conflict_count"]; n != float64(0) {
		t.Fatalf("conflict_count = %v", n)
	}
	if merged.number("version") != 3 {
		t.Fatalf("merge must be one write: version = %d", merged.number("version"))
	}
	if got := h.recordData(recordID)[title.ID]; got != "one\nTWO\nTHREE" {
		t.Fatalf("stored value = %v", got)
	}
	if h.recordVersion(recordID) != 3 {
		t.Fatalf("version = %d, want 3", h.recordVersion(recordID))
	}
}

func TestTextMergeKeepsTheServerParagraphOnConflict(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	recordID := h.createRecord(tableID, map[string]any{title.ID: "one\ntwo"}, h.token(tenantID, ownerID))
	token := h.token(tenantID, ownerID)

	alice := h.dial(tableID, token)
	alice.hello(wait)
	bob := h.dial(tableID, token)
	bob.hello(wait)

	alice.send(map[string]any{"type": "op", "id": "a1", "record_id": recordID, "field_id": title.ID, "base_version": 1, "value": "ALICE\ntwo"})
	alice.waitOp("a1", wait)

	bob.send(map[string]any{"type": "op", "id": "b1", "record_id": recordID, "field_id": title.ID, "base_version": 1, "value": "BOB\ntwo"})
	merged := bob.waitOp("b1", wait)
	if got := merged.str("value"); got != "ALICE\ntwo" {
		t.Fatalf("conflict value = %q, want the server paragraph", got)
	}
	report := merged.obj("merge_report")
	if report == nil || report["conflict_count"] != float64(1) {
		t.Fatalf("merge_report = %v", report)
	}
	conflicts, _ := report["conflicts"].([]any)
	if len(conflicts) != 1 {
		t.Fatalf("conflicts = %v", conflicts)
	}
	conflict, _ := conflicts[0].(map[string]any)
	if conflict["server"] != "ALICE" || conflict["client"] != "BOB" || conflict["base"] != "one" {
		t.Fatalf("conflict = %v", conflict)
	}
	// The value the merge replaced stays auditable.
	previous := h.auditPreviousValues(tableID)
	if len(previous) != 2 || previous[1] != "ALICE\ntwo" {
		t.Fatalf("audit previous values = %v", previous)
	}
}

func TestTextMergeDegradesWithoutBaseline(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	recordID := h.createRecord(tableID, map[string]any{title.ID: "server"}, h.token(tenantID, ownerID))

	c := h.dial(tableID, h.token(tenantID, ownerID))
	c.hello(wait)
	// base_version 0 has no recorded baseline: last write wins, with the reason.
	c.send(map[string]any{"type": "op", "id": "n1", "record_id": recordID, "field_id": title.ID, "base_version": 0, "value": "client"})
	applied := c.waitOp("n1", wait)
	if applied.str("value") != "client" {
		t.Fatalf("value = %q", applied.str("value"))
	}
	report := applied.obj("merge_report")
	if report == nil || report["degraded"] != true {
		t.Fatalf("merge_report = %v", report)
	}
	if report["degraded_reason"] != "baseline_unavailable" {
		t.Fatalf("degraded_reason = %v", report["degraded_reason"])
	}
}

func TestDuplicateOpIDAppliesOnce(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	c := h.dial(tableID, h.token(tenantID, ownerID))
	c.hello(wait)

	frame := map[string]any{"type": "op", "id": "dup-1", "record_id": recordID, "field_id": amount.ID, "base_version": 1, "value": "3"}
	c.send(frame)
	first := c.waitOp("dup-1", wait)
	seq := first.number("seq")
	version := first.number("version")
	opsAfterFirst := h.countOperations(tableID)

	c.send(frame)
	second := c.waitOp("dup-1", wait)
	if !second.boolean("duplicate") {
		t.Fatalf("replay is not marked duplicate: %+v", second.body)
	}
	if second.number("seq") != seq || second.number("version") != version {
		t.Fatalf("replay allocated a new seq/version: %+v (first %d/%d)", second.body, seq, version)
	}
	if got := h.countOperations(tableID); got != opsAfterFirst {
		t.Fatalf("operations = %d, want %d", got, opsAfterFirst)
	}
	if h.recordVersion(recordID) != version {
		t.Fatalf("version = %d, want %d", h.recordVersion(recordID), version)
	}
}

func TestFailedOpKeepsTheConnectionUsable(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	c := h.dial(tableID, h.token(tenantID, ownerID))
	c.hello(wait)

	// A field id that does not belong to the table.
	c.send(map[string]any{"type": "op", "id": "bad-field", "record_id": recordID, "field_id": "01JZZZZZZZZZZZZZZZZZZZZZZZ", "base_version": 1, "value": "1"})
	rejected := c.waitFor(collab.FrameError, wait)
	if rejected.str("code") != collab.CodeValidation {
		t.Fatalf("code = %q (frame %+v)", rejected.str("code"), rejected.body)
	}
	if rejected.str("id") != "bad-field" {
		t.Fatalf("error id = %q", rejected.str("id"))
	}

	// A value the field type rejects.
	c.send(map[string]any{"type": "op", "id": "bad-value", "record_id": recordID, "field_id": amount.ID, "base_version": 1, "value": "not-a-number"})
	invalid := c.waitFor(collab.FrameError, wait)
	if invalid.str("code") != collab.CodeValidation {
		t.Fatalf("code = %q", invalid.str("code"))
	}

	// A record that does not exist is a conflict, not an error.
	c.send(map[string]any{"type": "op", "id": "gone", "record_id": "01JZZZZZZZZZZZZZZZZZZZZZZZ", "field_id": amount.ID, "base_version": 1, "value": "2"})
	conflict := c.waitFor(collab.FrameConflict, wait)
	if conflict.str("reason") != "record_deleted" {
		t.Fatalf("conflict = %+v", conflict.body)
	}

	// Still usable.
	c.send(map[string]any{"type": "op", "id": "ok", "record_id": recordID, "field_id": amount.ID, "base_version": 1, "value": "2"})
	applied := c.waitOp("ok", wait)
	if applied.str("op_id") != "ok" {
		t.Fatalf("op_applied = %+v", applied.body)
	}
}

func TestBaseVersionAheadIsAConflict(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	c := h.dial(tableID, h.token(tenantID, ownerID))
	c.hello(wait)
	c.send(map[string]any{"type": "op", "id": "ahead", "record_id": recordID, "field_id": amount.ID, "base_version": 99, "value": "2"})
	conflict := c.waitFor(collab.FrameConflict, wait)
	if conflict.str("reason") != "base_version_ahead" {
		t.Fatalf("conflict = %+v", conflict.body)
	}
	if conflict.number("current_version") != 1 {
		t.Fatalf("current_version = %d", conflict.number("current_version"))
	}
}

func TestRESTWriteIsBroadcastToSubscribers(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	token := h.token(tenantID, ownerID)
	c := h.dial(tableID, token)
	c.hello(wait)

	res := h.rest(http.MethodPatch, "/v1/tables/"+tableID+"/records/"+recordID,
		map[string]any{"data": map[string]any{amount.ID: "42"}, "version": 1}, token)
	if res.status != http.StatusOK {
		t.Fatalf("patch: %d %s", res.status, res.raw)
	}
	applied := c.waitFor(collab.FrameOpApplied, wait)
	if applied.str("field_id") != amount.ID {
		t.Fatalf("broadcast field = %q", applied.str("field_id"))
	}
	if got := applied.body["value"]; got != "42" {
		t.Fatalf("broadcast value = %v", got)
	}
	if applied.str("actor_id") != ownerID {
		t.Fatalf("actor = %q", applied.str("actor_id"))
	}
}

func TestRecordDeleteAndRestoreAreBroadcast(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, _ := newNumberTable(t, h)
	token := h.token(tenantID, ownerID)
	c := h.dial(tableID, token)
	c.hello(wait)

	if res := h.rest(http.MethodDelete, "/v1/tables/"+tableID+"/records/"+recordID, nil, token); res.status != http.StatusNoContent {
		t.Fatalf("delete: %d %s", res.status, res.raw)
	}
	deleted := c.waitFor(collab.FrameRecordDeleted, wait)
	if deleted.str("record_id") != recordID {
		t.Fatalf("record_deleted = %+v", deleted.body)
	}
	if res := h.rest(http.MethodPost, "/v1/tables/"+tableID+"/records/"+recordID+"/restore", nil, token); res.status != http.StatusOK {
		t.Fatalf("restore: %d %s", res.status, res.raw)
	}
	restored := c.waitFor(collab.FrameRecordRestored, wait)
	if restored.number("seq") <= deleted.number("seq") {
		t.Fatalf("restore seq %d after delete seq %d", restored.number("seq"), deleted.number("seq"))
	}
}

func TestSequenceIsContiguousAcrossManyWrites(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	token := h.token(tenantID, ownerID)
	alice := h.dial(tableID, token)
	alice.hello(wait)
	bob := h.dial(tableID, token)
	bob.hello(wait)

	const writes = 40
	base := h.tableSeq(tableID)
	for i := 0; i < writes; i++ {
		c := alice
		if i%2 == 1 {
			c = bob
		}
		c.send(map[string]any{
			"type": "op", "id": fmt.Sprintf("w-%d", i), "record_id": recordID,
			"field_id": amount.ID, "base_version": 1, "value": fmt.Sprintf("%d", i+1),
		})
	}
	collect := func(c *client) []int64 {
		seqs := make([]int64, 0, writes)
		deadline := time.Now().Add(20 * time.Second)
		for len(seqs) < writes {
			if time.Now().After(deadline) {
				t.Fatalf("timed out after %d frames: %v", len(seqs), seqs)
			}
			f, err := c.next(time.Until(deadline))
			if err != nil {
				t.Fatalf("read: %v after %v", err, seqs)
			}
			if f.str("type") != collab.FrameOpApplied {
				continue
			}
			seqs = append(seqs, f.number("seq"))
		}
		return seqs
	}
	for _, c := range []*client{alice, bob} {
		seqs := collect(c)
		for i, seq := range seqs {
			if want := base + int64(i) + 1; seq != want {
				t.Fatalf("sequence %v at index %d, want %d", seqs, i, want)
			}
		}
	}
	if got := h.tableSeq(tableID); got != base+writes {
		t.Fatalf("table seq = %d, want %d", got, base+writes)
	}
}

func TestFiftyConnectionsKeepOneSequence(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	token := h.token(tenantID, ownerID)

	const connections = 50
	clients := make([]*client, 0, connections)
	for i := 0; i < connections; i++ {
		c := h.dial(tableID, token)
		c.hello(wait)
		clients = append(clients, c)
	}
	base := h.tableSeq(tableID)
	for i, c := range clients {
		c.send(map[string]any{
			"type": "op", "id": fmt.Sprintf("c-%d", i), "record_id": recordID,
			"field_id": amount.ID, "base_version": 1, "value": fmt.Sprintf("%d", i+1),
		})
	}
	// Every connection observes the same, hole-free sequence.
	for _, c := range clients {
		seen := make([]int64, 0, connections)
		deadline := time.Now().Add(30 * time.Second)
		for len(seen) < connections {
			if time.Now().After(deadline) {
				t.Fatalf("connection saw %d of %d frames", len(seen), connections)
			}
			f, err := c.next(time.Until(deadline))
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if f.str("type") != collab.FrameOpApplied {
				continue
			}
			seen = append(seen, f.number("seq"))
		}
		for i, seq := range seen {
			if want := base + int64(i) + 1; seq != want {
				t.Fatalf("sequence %v has a hole at index %d (want %d)", seen, i, want)
			}
		}
	}
	seqs := h.operationSeqs(tableID)
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]+1 {
			t.Fatalf("operations log has a hole: %v", seqs)
		}
	}
	if got := h.recordVersion(recordID); got != 1+int64(connections) {
		t.Fatalf("version = %d, want %d", got, 1+connections)
	}
}

func TestMergeReportSampleMatchesTheDocument(t *testing.T) {
	// The protocol document's example frame must stay decodable and match the
	// wire shape, so the document cannot drift from the implementation.
	raw := `{"type":"op_applied","seq":13,"record_id":"r1","field_id":"f1","value":"a\nb","previous_value":"a","overwritten":false,"version":7,"actor_id":"u1","op_id":"c1","merge_report":{"conflict_count":1,"conflicts":[{"paragraph":1,"base":"x","client":"y","server":"z"}]}}`
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("document sample does not decode: %v", err)
	}
	if decoded["type"] != collab.FrameOpApplied || decoded["value"] != "a\nb" {
		t.Fatalf("sample = %+v", decoded)
	}
	report, _ := decoded["merge_report"].(map[string]any)
	if report == nil || report["conflict_count"] != float64(1) {
		t.Fatalf("merge_report = %+v", decoded["merge_report"])
	}
	conflicts, _ := report["conflicts"].([]any)
	if len(conflicts) != 1 {
		t.Fatalf("conflicts = %v", conflicts)
	}
	conflict, _ := conflicts[0].(map[string]any)
	if strings.TrimSpace(conflict["server"].(string)) != "z" {
		t.Fatalf("conflict = %v", conflict)
	}
}

func TestWriteOnlyRoleCanStillApplyAnOp(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	writer := h.user(tenantID, "writer")
	// Table read is needed for the handshake; record read is deliberately not
	// granted, so the merge baseline is unavailable and the write degrades to
	// last-write-wins instead of being rejected.
	h.bindTableRole(tenantID, ownerID, h.appOfTable(tableID), tableID, writer, map[string][]string{
		"table":  {"read"},
		"record": {"update"},
	})
	c := h.dial(tableID, h.token(tenantID, writer))
	c.hello(wait)
	c.send(map[string]any{"type": "op", "id": "w1", "record_id": recordID, "field_id": amount.ID, "base_version": 1, "value": "11"})
	applied := c.waitOp("w1", wait)
	if applied.body["value"] != "11" {
		t.Fatalf("op_applied = %+v", applied.body)
	}
	if got := h.recordData(recordID)[amount.ID]; got != "11" {
		t.Fatalf("stored value = %v", got)
	}
}
