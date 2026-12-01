package io_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/gorilla/websocket"
)

// TestConfirmPublishesOneTableChangedFrame is the collaboration half of the
// contract: a confirmed import does not replay its suppressed operations, it
// sends one table_changed frame that names the range it replaced.
func TestConfirmPublishesOneTableChangedFrame(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	token := h.loginToken(h.tenant.UserID)
	conn := h.dialCollab(tableID, token)
	defer conn.Close()

	if hello := readFrame(t, conn); hello["type"] != "hello" {
		t.Fatalf("first frame = %v, want hello", hello)
	}

	const rows = 40
	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: csvOf("名称,数量", numberedRows(rows, "1")...)}))
	h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)

	frame := readUntil(t, conn, "table_changed", 15*time.Second)
	if frame["reason"] != "import" {
		t.Fatalf("reason = %v, want import (frame %v)", frame["reason"], frame)
	}
	if frame["records_changed"] != float64(rows) {
		t.Fatalf("records_changed = %v, want %d", frame["records_changed"], rows)
	}
	// Two client-writable cells per row, so the range is 1..2*rows.
	if frame["seq_from"] != float64(1) || frame["seq_to"] != float64(rows*2) {
		t.Fatalf("seq range = %v..%v, want 1..%d", frame["seq_from"], frame["seq_to"], rows*2)
	}
	if frame["table_id"] != tableID {
		t.Fatalf("table_id = %v, want %s", frame["table_id"], tableID)
	}
}

// TestDryRunDoesNotBroadcast keeps a report out of the collaboration channel: a
// dry run writes nothing, so a subscriber has nothing to reload.
func TestDryRunDoesNotBroadcast(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	token := h.loginToken(h.tenant.UserID)
	conn := h.dialCollab(tableID, token)
	defer conn.Close()
	if hello := readFrame(t, conn); hello["type"] != "hello" {
		t.Fatalf("first frame = %v, want hello", hello)
	}

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: csvOf("名称", "a"), dryRun: true}))
	h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)

	if frame, ok := tryFrame(t, conn, "table_changed", 1500*time.Millisecond); ok {
		t.Fatalf("a dry run broadcast a table_changed frame: %v", frame)
	}
}

// dialCollab opens the collaboration channel of one table with a real session
// token. The test credential header is an HTTP-only seam, so the handshake uses
// the production credential path.
func (h *harness) dialCollab(tableID, token string) *websocket.Conn {
	h.t.Helper()
	url := "ws" + strings.TrimPrefix(h.stack.Server.URL, "http") + "/v1/collab?table_id=" + tableID
	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	conn, res, err := websocket.DefaultDialer.Dial(url, header)
	if err != nil {
		status := 0
		if res != nil {
			status = res.StatusCode
		}
		h.t.Fatalf("dial collaboration channel: %v (status %d)", err, status)
	}
	return conn
}

// readFrame reads one JSON frame.
func readFrame(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(waitBudget(10 * time.Second))); err != nil {
		t.Fatalf("arm read deadline: %v", err)
	}
	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	var frame map[string]any
	if err := json.Unmarshal(payload, &frame); err != nil {
		t.Fatalf("decode frame: %v (%s)", err, payload)
	}
	return frame
}

// readUntil reads frames until one has the requested type. A per-operation
// frame is a failure: a confirmed import must not replay its cells.
func readUntil(t *testing.T, conn *websocket.Conn, want string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		frame := readFrame(t, conn)
		switch frame["type"] {
		case want:
			return frame
		case "op_applied", "record_deleted", "record_restored":
			t.Fatalf("the import replayed a per-operation frame: %v", frame)
		}
	}
	t.Fatalf("no %s frame arrived within %s", want, timeout)
	return nil
}

// tryFrame reads frames until one has the requested type or the window closes.
func tryFrame(t *testing.T, conn *websocket.Conn, want string, window time.Duration) (map[string]any, bool) {
	t.Helper()
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		if err := conn.SetReadDeadline(deadline); err != nil {
			t.Fatalf("set read deadline: %v", err)
		}
		_, payload, err := conn.ReadMessage()
		if err != nil {
			return nil, false
		}
		var frame map[string]any
		if err := json.Unmarshal(payload, &frame); err != nil {
			t.Fatalf("decode frame: %v (%s)", err, payload)
		}
		if frame["type"] == want {
			return frame, true
		}
	}
	return nil, false
}

// TestWriteAfterImportDoesNotRaiseABroadcastGap is the regression of the summary
// cursor: the frame of a bulk write represents the whole suppressed range, so the
// next ordinary write must follow it immediately instead of looking like a hole
// in the sequence (which would be buffered for one gap period and alerted).
func TestWriteAfterImportDoesNotRaiseABroadcastGap(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	token := h.loginToken(h.tenant.UserID)
	conn := h.dialCollab(tableID, token)
	defer conn.Close()
	if hello := readFrame(t, conn); hello["type"] != "hello" {
		t.Fatalf("first frame = %v, want hello", hello)
	}

	const rows = 20
	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: csvOf("名称,数量", numberedRows(rows, "1")...)}))
	h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	// Two client-writable cells per row: the summary stands for seq 1..2*rows.
	summary := readUntil(t, conn, "table_changed", 15*time.Second)
	if summary["seq_to"] != float64(rows*2) {
		t.Fatalf("seq_to = %v, want %d", summary["seq_to"], rows*2)
	}

	// One ordinary write right after the import.
	res := h.do(http.MethodPost, "/v1/tables/"+tableID+"/records", map[string]any{
		"data": map[string]any{h.name.FieldID: "after-the-import"},
	})
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("create record = %d %s", res.StatusCode, readAll(t, res))
	}
	// The gap flush waits DefaultGapFlush (one second); the frame has to arrive
	// well before that, because it is delivered while the write is committed.
	applied := readUntilWithin(t, conn, "op_applied", 800*time.Millisecond)
	if applied["seq"] != float64(rows*2+1) {
		t.Fatalf("op seq = %v, want %d", applied["seq"], rows*2+1)
	}

	// And the false gap alert never happens: give the gap timer more than its
	// whole period before looking for it.
	time.Sleep(1500 * time.Millisecond)
	if got := h.countGapAlerts(); got != 0 {
		t.Fatalf("the import raised %d collab.broadcast_gap alert(s)", got)
	}
}

// readUntilWithin reads frames until one has the requested type, and fails when
// the window closes first. Unlike readUntil the deadline is the socket deadline,
// so a frame that arrives late is a failure rather than a pass.
func readUntilWithin(t *testing.T, conn *websocket.Conn, want string, window time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(window)
	for {
		if err := conn.SetReadDeadline(deadline); err != nil {
			t.Fatalf("set read deadline: %v", err)
		}
		_, payload, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("%s did not arrive within %s: %v", want, window, err)
		}
		var frame map[string]any
		if err := json.Unmarshal(payload, &frame); err != nil {
			t.Fatalf("decode frame: %v (%s)", err, payload)
		}
		if frame["type"] == want {
			return frame
		}
	}
}
