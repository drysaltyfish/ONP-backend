package collab_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/crdt"
)

// arbitrationWindow is how long a test lets one operation reach the point where
// the cell write blocks on the row lock the test holds, so that the next
// operation reads the record before that write is visible. It is the window the
// review describes as "B 读早于 A 提交": the arbitration has to survive a caller
// that read the record before the competing write committed.
const arbitrationWindow = 500 * time.Millisecond

// TestConcurrentTextUpdatesKeepBothCharactersWhenTheSnapshotIsStale pins F-COL-007
// for two edits that are concurrent *at the server*, not only at the client:
// the second operation reads the record before the first one committed. The
// document of the cell is the only authority that can arbitrate that pair, so
// the read it judges against has to happen under the same lock as the write.
func TestConcurrentTextUpdatesKeepBothCharactersWhenTheSnapshotIsStale(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, field := textCell(t, h, "abc")
	token := h.token(tenantID, ownerID)

	alice := h.textPeer(t, tableID, token)
	alice.syncText(t, recordID, field.ID)
	bob := h.textPeer(t, tableID, token)
	bob.syncText(t, recordID, field.ID)

	aliceDelta := alice.edit(t, func(doc *crdt.Doc) { doc.Insert(1, "X") })
	bobDelta := bob.edit(t, func(doc *crdt.Doc) { doc.Append("Y") })

	// Stall the committed write of the first operation on the record row, so the
	// second operation reads the record (and takes the document lock) while the
	// first is still uncommitted. Without the stall the two operations can simply
	// take turns, which is what the existing "Concurrent" cases assert.
	gate, err := h.pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin the gate transaction: %v", err)
	}
	defer func() { _ = gate.Rollback(context.Background()) }()
	if _, err := gate.Exec(t.Context(), "SELECT 1 FROM records WHERE id=$1 FOR UPDATE", recordID); err != nil {
		t.Fatalf("lock the record row: %v", err)
	}

	alice.sendOp(t, "a1", recordID, field.ID, 1, aliceDelta, nil)
	time.Sleep(arbitrationWindow)
	bob.sendOp(t, "b1", recordID, field.ID, 1, bobDelta, nil)
	time.Sleep(arbitrationWindow)
	if err := gate.Rollback(t.Context()); err != nil {
		t.Fatalf("release the record row: %v", err)
	}

	alice.waitApplied(t, "a1")
	alice.waitApplied(t, "b1")
	bob.waitApplied(t, "b1")

	final := storedText(t, h, recordID, field.ID)
	if len(final) != 5 || !strings.Contains(final, "X") || !strings.Contains(final, "Y") {
		t.Fatalf("stored text = %q, want both concurrent characters (aXbcY)", final)
	}
	if alice.doc.Text() != final || bob.doc.Text() != final {
		t.Fatalf("peers did not converge: alice=%q bob=%q server=%q", alice.doc.Text(), bob.doc.Text(), final)
	}
	// A write that rebuilt the document from the rendered value is the silent
	// loss this test exists for: it must not be reported for two live edits.
	for _, ev := range h.alert.list() {
		if ev.Source == "collab.text_crdt" && ev.Context["reason"] == collab.TextStateDiverged {
			t.Fatalf("concurrent writes were reported as %s: %+v", collab.TextStateDiverged, ev)
		}
	}
	// The delta of both operations is durable: the character history of the cell
	// is not rewritten by the second write.
	h.eventually(t, 2, "SELECT count(*) FROM text_crdt_updates WHERE record_id=$1", recordID)
}

// TestTextWriteIsRejectedWhenTheRecordCannotBeRead pins the rule of op.go: a
// text cell whose current value cannot be read cannot be merged, and a merge
// that silently degrades to a whole-cell overwrite loses a paragraph. The write
// path already refuses the binary member that way; the value member has to
// follow the same rule instead of overwriting the cell.
func TestTextWriteIsRejectedWhenTheRecordCannotBeRead(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, field := textCell(t, h, "abc")
	writer := h.user(tenantID, "writer")
	// Table read is needed for the handshake; record read is deliberately not
	// granted, so the current value of the cell cannot be read.
	h.bindTableRole(tenantID, ownerID, h.appOfTable(tableID), tableID, writer, map[string][]string{
		"table":  {"read"},
		"record": {"update"},
	})
	c := h.dial(tableID, h.token(tenantID, writer))
	c.hello(wait)
	c.send(map[string]any{
		"type": "op", "id": "v1", "record_id": recordID, "field_id": field.ID,
		"base_version": 1, "value": "overwritten",
	})
	f := c.waitAny(wait)
	if f.str("type") != collab.FrameError {
		t.Fatalf("frame = %+v, want an error instead of a silent overwrite", f.body)
	}
	if got := storedText(t, h, recordID, field.ID); got != "abc" {
		t.Fatalf("stored text = %q, a write without a readable current value changed it", got)
	}
	if got := h.countOperations(tableID); got != 1 {
		t.Fatalf("operations = %d, want only the creation of the record", got)
	}
}
