package collab_test

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/crdt"
	"github.com/bitnp/onp-backend/internal/data"
)

// textPeer is one client of a collaborative text cell: the socket plus the
// document it synced from the server, which is what a Yjs client holds.
type textPeer struct {
	*client
	doc *crdt.Doc
	// sv is the state vector of the last sync or local edit.
	sv []byte
}

// textPeer dials a connection and returns the simulated text client.
func (h *harness) textPeer(t *testing.T, tableID, token string) *textPeer {
	t.Helper()
	c := h.dial(tableID, token)
	c.hello(wait)
	return &textPeer{client: c, doc: crdt.New(0)}
}

// frameUpdate decodes a base64 update member of a frame and fails the test when
// it is not valid base64, which is also the wire contract.
func frameUpdate(t *testing.T, f frame, key string) []byte {
	t.Helper()
	raw := f.str(key)
	if raw == "" {
		return nil
	}
	decoded, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		t.Fatalf("frame member %q is not base64: %v (%+v)", key, err, f.body)
	}
	return decoded
}

// apply installs one received update in the local document and moves the state
// vector forward, like a Yjs client applying a remote update.
func (p *textPeer) apply(t *testing.T, update []byte) {
	t.Helper()
	if len(update) == 0 {
		return
	}
	if err := p.doc.ApplyUpdate(update); err != nil {
		t.Fatalf("peer rejected an update: %v", err)
	}
	p.sv = p.doc.StateVector()
}

// observe integrates the delta of a broadcast, so waiting for one frame does not
// silently drop the characters of another.
func (p *textPeer) observe(t *testing.T, f frame) {
	t.Helper()
	if f.str("type") != collab.FrameOpApplied {
		return
	}
	p.apply(t, frameUpdate(t, f, "text_update"))
}

// edit applies one local change and returns the update that carries it.
func (p *textPeer) edit(t *testing.T, change func(doc *crdt.Doc)) []byte {
	t.Helper()
	change(p.doc)
	update, err := p.doc.Diff(p.sv)
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	p.sv = p.doc.StateVector()
	return update
}

// sendOp sends one text operation. An empty update sends the value path instead,
// which is how a degraded write is requested.
func (p *textPeer) sendOp(t *testing.T, opID, recordID, fieldID string, baseVersion int64, update []byte, value any) {
	t.Helper()
	body := map[string]any{
		"type": "op", "id": opID, "record_id": recordID, "field_id": fieldID,
		"base_version": baseVersion,
	}
	if len(update) > 0 {
		body["text_update"] = base64.StdEncoding.EncodeToString(update)
	}
	if value != nil {
		body["value"] = value
	}
	p.send(body)
}

// waitApplied waits for the op_applied of one operation, integrating the deltas
// of the frames it reads on the way.
func (p *textPeer) waitApplied(t *testing.T, opID string) frame {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		f, err := p.next(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for op %q: %v", opID, err)
		}
		p.observe(t, f)
		if f.str("type") == collab.FrameOpApplied && f.str("op_id") == opID {
			return f
		}
	}
}

// waitSync waits for the answer of a text_state request.
func (p *textPeer) waitSync(t *testing.T) frame {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		f, err := p.next(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for a text sync: %v", err)
		}
		if typ := f.str("type"); typ == collab.FrameTextUpdate || typ == collab.FrameTextSnapshot {
			return f
		}
		p.observe(t, f)
	}
}

// syncText asks the server for what this peer is missing and adopts the answer.
func (p *textPeer) syncText(t *testing.T, recordID, fieldID string) frame {
	t.Helper()
	body := map[string]any{"type": "text_state", "record_id": recordID, "field_id": fieldID}
	if len(p.sv) > 0 {
		body["state_vector"] = base64.StdEncoding.EncodeToString(p.sv)
	}
	p.send(body)
	f := p.waitSync(t)
	if f.str("type") == collab.FrameTextSnapshot {
		// A snapshot is the whole document, not an increment: the client replaces
		// its state with it (a merged snapshot would duplicate the text when the
		// server had to rebuild the character history).
		p.doc = crdt.New(0)
	}
	p.apply(t, frameUpdate(t, f, "update"))
	return f
}

// waitRefusal waits for the answer of a refused operation, skipping the
// broadcasts of other activity on the table.
func (p *textPeer) waitRefusal(t *testing.T) frame {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		f, err := p.next(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for a refusal: %v", err)
		}
		switch f.str("type") {
		case collab.FrameConflict, collab.FrameError:
			return f
		}
		p.observe(t, f)
	}
}

// textCell creates a table with a text field and one record holding seed text.
func textCell(t *testing.T, h *harness, seed string) (tenantID, ownerID, tableID, recordID string, field data.Field) {
	t.Helper()
	tenantID, ownerID, tableID, field = newTable(t, h)
	recordID = h.createRecord(tableID, map[string]any{field.ID: seed}, h.token(tenantID, ownerID))
	return tenantID, ownerID, tableID, recordID, field
}

// storedText reads the rendered text of one cell from records.data.
func storedText(t *testing.T, h *harness, recordID, fieldID string) string {
	t.Helper()
	value := h.recordData(recordID)[fieldID]
	if value == nil {
		return ""
	}
	text, ok := value.(string)
	if !ok {
		t.Fatalf("stored value = %v, want text", value)
	}
	return text
}

// eventually polls a count query until it reaches want. The CRDT log is written
// after the cell write commits, so a client observes op_applied a moment before
// the delta is durable.
func (h *harness) eventually(t *testing.T, want int, query string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := h.countRows(query, args...)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("count of %q = %d, want %d", query, got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// eventuallyValue polls a scalar query until it reaches want.
func (h *harness) eventuallyValue(t *testing.T, want int64, query string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var got int64
		if err := h.pool.QueryRow(t.Context(), query, args...).Scan(&got); err != nil {
			t.Fatalf("read %q: %v", query, err)
		}
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("value of %q = %d, want %d", query, got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestConcurrentTextUpdatesAtDifferentPositionsKeepBoth(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, field := textCell(t, h, "abc")
	token := h.token(tenantID, ownerID)

	alice := h.textPeer(t, tableID, token)
	if f := alice.syncText(t, recordID, field.ID); f.str("type") != collab.FrameTextSnapshot {
		t.Fatalf("first sync = %q, want a snapshot", f.str("type"))
	}
	if got := alice.doc.Text(); got != "abc" {
		t.Fatalf("synced text = %q", got)
	}
	bob := h.textPeer(t, tableID, token)
	bob.syncText(t, recordID, field.ID)

	aliceDelta := alice.edit(t, func(doc *crdt.Doc) { doc.Insert(1, "X") })
	alice.sendOp(t, "a1", recordID, field.ID, 1, aliceDelta, nil)
	if applied := alice.waitApplied(t, "a1"); applied.str("value") != "aXbc" {
		t.Fatalf("first render = %q", applied.str("value"))
	}

	// Bob has not integrated alice's characters yet: the two edits are
	// concurrent, which is what the merge has to keep.
	bobDelta := bob.edit(t, func(doc *crdt.Doc) { doc.Insert(3, "Y") })
	bob.sendOp(t, "b1", recordID, field.ID, 1, bobDelta, nil)
	applied := bob.waitApplied(t, "b1")
	if got := applied.str("value"); got != "aXbcY" {
		t.Fatalf("merged render = %q, want aXbcY", got)
	}
	if got := storedText(t, h, recordID, field.ID); got != "aXbcY" {
		t.Fatalf("stored text = %q", got)
	}

	// Each peer receives the other's delta in the broadcast and converges.
	alice.waitApplied(t, "b1")
	if alice.doc.Text() != "aXbcY" || bob.doc.Text() != "aXbcY" {
		t.Fatalf("peers did not converge: alice=%q bob=%q", alice.doc.Text(), bob.doc.Text())
	}
	if len(frameUpdate(t, applied, "text_update")) == 0 {
		t.Fatal("op_applied of a text op carries no text_update")
	}
}

func TestConcurrentTextUpdatesAtTheSamePositionConverge(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, field := textCell(t, h, "abc")
	token := h.token(tenantID, ownerID)

	alice := h.textPeer(t, tableID, token)
	alice.syncText(t, recordID, field.ID)
	bob := h.textPeer(t, tableID, token)
	bob.syncText(t, recordID, field.ID)

	aliceDelta := alice.edit(t, func(doc *crdt.Doc) { doc.Insert(1, "A") })
	bobDelta := bob.edit(t, func(doc *crdt.Doc) { doc.Insert(1, "B") })
	alice.sendOp(t, "a1", recordID, field.ID, 1, aliceDelta, nil)
	alice.waitApplied(t, "a1")
	bob.sendOp(t, "b1", recordID, field.ID, 1, bobDelta, nil)
	merged := bob.waitApplied(t, "b1")

	text := merged.str("value")
	if len(text) != 5 {
		t.Fatalf("merged text = %q, want both characters", text)
	}
	if !strings.Contains(text, "A") || !strings.Contains(text, "B") {
		t.Fatalf("merged text = %q, an edit was dropped", text)
	}
	alice.waitApplied(t, "b1")
	if alice.doc.Text() != text || bob.doc.Text() != text {
		t.Fatalf("peers did not converge: alice=%q bob=%q server=%q", alice.doc.Text(), bob.doc.Text(), text)
	}
	if got := storedText(t, h, recordID, field.ID); got != text {
		t.Fatalf("stored text = %q, want %q", got, text)
	}
}

func TestTextStateCatchesUpIncrementallyAfterAReconnect(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, field := textCell(t, h, "hello")
	token := h.token(tenantID, ownerID)

	alice := h.textPeer(t, tableID, token)
	alice.syncText(t, recordID, field.ID)
	bob := h.textPeer(t, tableID, token)
	bob.syncText(t, recordID, field.ID)
	stale := bob.sv

	delta := alice.edit(t, func(doc *crdt.Doc) { doc.Append(" world") })
	alice.sendOp(t, "a1", recordID, field.ID, 1, delta, nil)
	alice.waitApplied(t, "a1")

	// Bob was away: a new connection with the state vector it left with is
	// caught up with the delta only, not the whole document.
	bob.closeNow()
	returned := h.textPeer(t, tableID, token)
	returned.doc = bob.doc // the client kept its document across the reconnect
	returned.sv = stale
	f := returned.syncText(t, recordID, field.ID)
	if f.str("type") != collab.FrameTextUpdate {
		t.Fatalf("catch-up = %q, want an incremental text_update", f.str("type"))
	}
	if got := returned.doc.Text(); got != "hello world" {
		t.Fatalf("caught up text = %q", got)
	}
	// A second request has nothing left to send: the encoded empty update changes
	// nothing in the peer.
	before := returned.doc.Text()
	returned.syncText(t, recordID, field.ID)
	if returned.doc.Text() != before {
		t.Fatalf("an up-to-date peer changed: %q -> %q", before, returned.doc.Text())
	}
}

func TestTextStateSendsASnapshotWhenThePeerIsTooFarBehind(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, field := textCell(t, h, "hello")
	token := h.token(tenantID, ownerID)

	peer := h.textPeer(t, tableID, token)
	peer.syncText(t, recordID, field.ID)
	stale := peer.sv

	// The server loses the character history of the cell (a restored backup, a
	// wiped cache) but keeps the rendered value; a stale cursor can no longer be
	// diffed against it.
	if _, err := h.pool.Exec(t.Context(), "DELETE FROM text_crdt_updates"); err != nil {
		t.Fatalf("delete deltas: %v", err)
	}
	if _, err := h.pool.Exec(t.Context(), "DELETE FROM text_crdt"); err != nil {
		t.Fatalf("delete baselines: %v", err)
	}
	peer.closeNow()
	returned := h.textPeer(t, tableID, token)
	returned.doc = peer.doc
	returned.sv = stale
	f := returned.syncText(t, recordID, field.ID)
	if f.str("type") != collab.FrameTextSnapshot {
		t.Fatalf("catch-up = %q, want a text_snapshot", f.str("type"))
	}
	if got := returned.doc.Text(); got != "hello" {
		t.Fatalf("snapshot text = %q", got)
	}
	if len(f.list("warnings")) == 0 {
		t.Fatalf("a rebuilt document has no warning: %+v", f.body)
	}
}

func TestCompactionFoldsTheDeltaLogIntoTheSnapshot(t *testing.T) {
	h := newHarnessText(t, 3, 0)
	tenantID, ownerID, tableID, recordID, field := textCell(t, h, "a")
	token := h.token(tenantID, ownerID)

	peer := h.textPeer(t, tableID, token)
	peer.syncText(t, recordID, field.ID)
	var lastSeq int64
	for i, opID := range []string{"c1", "c2", "c3"} {
		delta := peer.edit(t, func(doc *crdt.Doc) { doc.Append([]string{"b", "c", "d"}[i]) })
		peer.sendOp(t, opID, recordID, field.ID, 1, delta, nil)
		lastSeq = peer.waitApplied(t, opID).number("seq")
	}
	if got := storedText(t, h, recordID, field.ID); got != "abcd" {
		t.Fatalf("stored text = %q", got)
	}
	// The delta of an operation is written after the cell write commits, so a
	// client can observe op_applied a moment before the log holds the delta.
	h.eventually(t, 0, "SELECT count(*) FROM text_crdt_updates WHERE record_id=$1", recordID)
	h.eventuallyValue(t, lastSeq, "SELECT through_seq FROM text_crdt WHERE record_id=$1 AND field_id=$2", recordID, field.ID)

	// One delta after the baseline, then a new peer rebuilds the text from the
	// snapshot plus that delta.
	delta := peer.edit(t, func(doc *crdt.Doc) { doc.Append("e") })
	peer.sendOp(t, "c4", recordID, field.ID, 1, delta, nil)
	c4 := peer.waitApplied(t, "c4")
	if degraded := c4.obj("merge_report"); degraded != nil && degraded["degraded"] == true {
		t.Fatalf("a peer that is in sync was reported as degraded: %v", degraded)
	}
	h.eventually(t, 1, "SELECT count(*) FROM text_crdt_updates WHERE record_id=$1", recordID)
	if got := storedText(t, h, recordID, field.ID); got != "abcde" {
		t.Fatalf("stored text = %q", got)
	}
	fresh := h.textPeer(t, tableID, token)
	fresh.syncText(t, recordID, field.ID)
	if got := fresh.doc.Text(); got != "abcde" {
		t.Fatalf("rebuilt text = %q", got)
	}
}

func TestTextUpdateWithoutBaselineStillWritesAndWarns(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, field := textCell(t, h, "server")
	token := h.token(tenantID, ownerID)

	peer := h.textPeer(t, tableID, token)
	peer.syncText(t, recordID, field.ID)
	// The baseline disappears while the client keeps its document.
	if _, err := h.pool.Exec(t.Context(), "DELETE FROM text_crdt_updates"); err != nil {
		t.Fatalf("delete deltas: %v", err)
	}
	if _, err := h.pool.Exec(t.Context(), "DELETE FROM text_crdt"); err != nil {
		t.Fatalf("delete baselines: %v", err)
	}

	delta := peer.edit(t, func(doc *crdt.Doc) { doc.Insert(0, "X") })
	peer.sendOp(t, "d1", recordID, field.ID, 1, delta, peer.doc.Text())
	applied := peer.waitApplied(t, "d1")
	report := applied.obj("merge_report")
	if report == nil || report["degraded"] != true {
		t.Fatalf("merge_report = %v, want a degraded report", report)
	}
	if report["degraded_reason"] != collab.TextSnapshotMissing {
		t.Fatalf("degraded_reason = %v", report["degraded_reason"])
	}
	if warnings, _ := report["warnings"].([]any); len(warnings) == 0 {
		t.Fatalf("degraded report has no warning: %v", report)
	}
	if got := storedText(t, h, recordID, field.ID); got != "Xserver" {
		t.Fatalf("stored text = %q, want the merged text", got)
	}
	if n := h.alert.countSource("collab.text_crdt"); n == 0 {
		t.Fatal("a degraded document raised no alert")
	}
	// The write did not come from the document, so the stale character history
	// is not kept as the baseline of the next merge.
	h.eventually(t, 0, "SELECT count(*) FROM text_crdt WHERE record_id=$1", recordID)
}

func TestTextUpdateOnANonTextFieldKeepsLastWriteWins(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	token := h.token(tenantID, ownerID)

	c := h.dial(tableID, token)
	c.hello(wait)
	c.send(map[string]any{
		"type": "op", "id": "n1", "record_id": recordID, "field_id": amount.ID,
		"base_version": 1, "value": "7", "text_update": base64.StdEncoding.EncodeToString([]byte{0x01, 0x02}),
	})
	applied := c.waitOp("n1", wait)
	if applied.str("value") != "7" {
		t.Fatalf("value = %q, want the submitted number", applied.str("value"))
	}
	if got := h.recordData(recordID)[amount.ID]; got != "7" {
		t.Fatalf("stored value = %v", got)
	}
}

func TestTextUpdateWithoutWritePermissionKeepsTheConnection(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, field := textCell(t, h, "abc")
	reader := h.user(tenantID, "reader")
	// The record is readable and writable; the text field alone is not, which is
	// the field-level denial a text op has to report.
	h.bindScopedRole(tenantID, ownerID, h.appOfTable(tableID), tableID, reader,
		map[string][]string{"table": {"read"}, "record": {"read", "update"}}, nil,
		map[string]any{field.ID: map[string]any{"write": false}})
	peer := h.textPeer(t, tableID, h.token(tenantID, reader))
	peer.syncText(t, recordID, field.ID)
	delta := peer.edit(t, func(doc *crdt.Doc) { doc.Insert(0, "Z") })
	peer.sendOp(t, "r1", recordID, field.ID, 1, delta, nil)
	f := peer.waitRefusal(t)
	if f.str("type") != collab.FrameError || f.str("code") != "field.forbidden" {
		t.Fatalf("frame = %+v, want field.forbidden", f.body)
	}
	if got := storedText(t, h, recordID, field.ID); got != "abc" {
		t.Fatalf("stored text = %q, a refused write changed it", got)
	}
	// The connection survives a refused frame.
	peer.send(map[string]any{"type": "presence", "state": "away"})
	peer.sendOp(t, "r2", recordID, field.ID, 1, delta, nil)
	if again := peer.waitRefusal(t); again.str("type") != collab.FrameError {
		t.Fatalf("frame = %+v, want the same refusal on the open connection", again.body)
	}
}

func TestTextUpdateOnADeletedRecordIsRejectedUntilRestored(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, field := textCell(t, h, "abc")
	token := h.token(tenantID, ownerID)
	peer := h.textPeer(t, tableID, token)
	peer.syncText(t, recordID, field.ID)

	res := h.rest(http.MethodDelete, "/v1/tables/"+tableID+"/records/"+recordID, nil, token)
	if res.status != http.StatusNoContent {
		t.Fatalf("delete record: %d %s", res.status, res.raw)
	}
	delta := peer.edit(t, func(doc *crdt.Doc) { doc.Insert(0, "Z") })
	peer.sendOp(t, "x1", recordID, field.ID, 1, delta, nil)
	if f := peer.waitRefusal(t); f.str("type") != collab.FrameConflict || f.str("reason") != "record_deleted" {
		t.Fatalf("frame = %+v, want a record_deleted conflict", f.body)
	}

	restored := h.rest(http.MethodPost, "/v1/tables/"+tableID+"/records/"+recordID+"/restore", nil, token)
	if restored.status != http.StatusOK {
		t.Fatalf("restore record: %d %s", restored.status, restored.raw)
	}
	if got := storedText(t, h, recordID, field.ID); got != "abc" {
		t.Fatalf("restored text = %q", got)
	}
	// The document of the cell still matches the restored value, so a peer that
	// syncs again keeps writing without a rebuild.
	fresh := h.textPeer(t, tableID, token)
	fresh.syncText(t, recordID, field.ID)
	if got := fresh.doc.Text(); got != "abc" {
		t.Fatalf("restored sync text = %q", got)
	}
	delta = fresh.edit(t, func(doc *crdt.Doc) { doc.Append("d") })
	fresh.sendOp(t, "x2", recordID, field.ID, 1, delta, nil)
	applied := fresh.waitApplied(t, "x2")
	if applied.str("value") != "abcd" {
		t.Fatalf("value = %q, want abcd", applied.str("value"))
	}
	if report := applied.obj("merge_report"); report != nil && report["degraded"] == true {
		t.Fatalf("a restored cell was reported as degraded: %v", report)
	}
}
