package collab_test

import (
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
)

// TestSnapshotStopsFeedingAFullQueue pins the snapshot sender against the
// 1013/reconnect thrash of a slow client: once a frame does not fit, the rest
// of the snapshot must not be poured into the same closed queue (which used to
// alert once per remaining chunk).
func TestSnapshotStopsFeedingAFullQueue(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, field := newTable(t, h)
	token := h.token(tenantID, ownerID)
	// Large records make one chunk big enough that the writer blocks on the
	// socket, so the queue stays full while the chunk loop keeps reading pages.
	big := strings.Repeat("x", 99000)
	for i := 0; i < 16; i++ {
		h.createRecord(tableID, map[string]any{field.ID: big}, token)
	}
	// QueueBytes is smaller than one chunk on purpose: a frame that cannot fit
	// is an overflow by definition, so the alert does not depend on whether the
	// socket buffer happens to block (Linux autotuning absorbs megabytes, Windows
	// does not, and a CI runner sits somewhere in between).
	h.setLimits(collab.Limits{
		QueueMessages: 1, QueueBytes: 1024,
		SnapshotChunkRecords: 1, ResumeMaxOps: 1,
	})
	c := h.dial(tableID, token)
	c.hello(wait)
	// The client stops reading and gets a tiny window: the writer blocks on the
	// first chunk and the queue overflows for the rest of the snapshot.
	c.shrinkReadBuffer(512)
	c.send(map[string]any{"type": "resume", "since": 0})

	// One alert per overflow means the loop kept going after the queue was over.
	deadline := time.Now().Add(wait)
	for overflowAlerts(h) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if got := overflowAlerts(h); got != 1 {
		t.Fatalf("backpressure alerts = %d, want 1: the snapshot kept feeding a full queue", got)
	}
}

// overflowAlerts counts the alerts raised when a subscriber could not keep up.
func overflowAlerts(h *harness) int {
	n := 0
	for _, ev := range h.alert.list() {
		if ev.Source == "collab.backpressure" && ev.Summary == "a collaboration subscriber could not keep up and was disconnected" {
			n++
		}
	}
	return n
}
