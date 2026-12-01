package collab_test

import (
	"fmt"
	"testing"

	"github.com/gorilla/websocket"
)

// sendRaw writes one literal JSON text message, so a test can put a number on
// the wire that a Go map[string]any would have turned into a string or an
// imprecise float64 before writing.
func (c *client) sendRaw(payload string) {
	c.t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
		c.t.Fatalf("write raw frame: %v", err)
	}
}

// TestOpFrameKeepsLargeIntegersExact is the collaboration half of the
// UseNumber contract of docs/agents/http-layer.md §4. An op frame reaches the
// same cell write as the REST body, so a JSON integer above 2^53 must arrive
// exactly instead of being rounded through float64 on the way in.
func TestOpFrameKeepsLargeIntegersExact(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	c := h.dial(tableID, h.token(tenantID, ownerID))
	c.hello(wait)

	const exact = "9007199254740993" // 2^53+1: not representable as a float64
	c.sendRaw(fmt.Sprintf(`{"type":"op","id":"big-1","record_id":%q,"field_id":%q,"base_version":1,"value":%s}`,
		recordID, amount.ID, exact))

	applied := c.waitOp("big-1", wait)
	if got := applied.str("value"); got != exact {
		t.Fatalf("op_applied value = %v, want %s", applied.body["value"], exact)
	}
	if got := h.recordData(recordID)[amount.ID]; got != exact {
		t.Fatalf("stored value = %v, want %s", got, exact)
	}
}
