package search_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/gorilla/websocket"
)

// TestSearchSeesTheRenderedTextOfACollaborationWrite pins the derivation rule of
// spec D5.5 for the index: a collaborative text write renders into records.data
// and the search index follows that rendered value, never the CRDT state.
func TestSearchSeesTheRenderedTextOfACollaborationWrite(t *testing.T) {
	h := newHarness(t)
	record := h.record(map[string]any{"title": "协同记录", "notes": "初始文本"})
	token := h.loginToken(t)

	url := "ws" + strings.TrimPrefix(h.stack.Server.URL, "http") +
		"/v1/collab?table_id=" + h.table + "&access_token=" + token
	conn, res, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		status := 0
		body := ""
		if res != nil {
			status = res.StatusCode
			body = res.Status
		}
		t.Fatalf("dial collaboration: %v (%d %s)", err, status, body)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}

	// hello must arrive first; the client may not act before it.
	var hello map[string]any
	if err := conn.ReadJSON(&hello); err != nil {
		t.Fatalf("read hello: %v", err)
	}
	if kind, _ := hello["type"].(string); kind != "hello" {
		t.Fatalf("first frame = %v, want hello", hello)
	}

	// One text operation: the paragraph merge renders the value and the record
	// write path stores it in records.data.
	op := map[string]any{
		"type": "op", "id": "op-" + testIDs.New(), "record_id": record.ID,
		"field_id": h.notes, "base_version": record.Version,
		"value": "协同写入的报销说明",
	}
	if err := conn.WriteJSON(op); err != nil {
		t.Fatalf("write op: %v", err)
	}
	applied := false
	for attempt := 0; attempt < 20 && !applied; attempt++ {
		var frame map[string]any
		if err := conn.ReadJSON(&frame); err != nil {
			t.Fatalf("read frame: %v", err)
		}
		switch kind, _ := frame["type"].(string); kind {
		case "op_applied":
			applied = true
		case "conflict", "error":
			t.Fatalf("collaboration write failed: %v", frame)
		}
	}
	if !applied {
		t.Fatalf("no op_applied frame arrived")
	}

	search := h.search("协同写入", h.admin)
	if search.status != http.StatusOK {
		t.Fatalf("search = %d %s", search.status, search.raw)
	}
	if ids := recordIDs(search); len(ids) != 1 || ids[0] != record.ID {
		t.Fatalf("items = %v, want the collaboratively written record %s: %s", ids, record.ID, search.raw)
	}
	if fragments := fragmentsOf(search, record.ID, h.notes); len(fragments) == 0 {
		t.Fatalf("no highlight for the rendered text: %s", search.raw)
	}
}

// loginToken obtains a real access token for the fixture administrator: the
// collaboration handshake authenticates the connection itself and does not use
// the test credential bridge.
func (h *harness) loginToken(t *testing.T) string {
	t.Helper()
	var username string
	if err := h.pool.QueryRow(context.Background(), "SELECT username FROM users WHERE id=$1", h.admin).Scan(&username); err != nil {
		t.Fatalf("load administrator username: %v", err)
	}
	payload, err := json.Marshal(map[string]string{"username": username, "password": testutil.DefaultPassword})
	if err != nil {
		t.Fatalf("encode login: %v", err)
	}
	res, err := h.stack.Client().Post(h.stack.Server.URL+"/v1/auth/login", "application/json", strings.NewReader(string(payload)))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer res.Body.Close()
	var body map[string]any
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	token, _ := body["access_token"].(string)
	if token == "" {
		t.Fatalf("login returned no access token: %v", body)
	}
	return token
}
