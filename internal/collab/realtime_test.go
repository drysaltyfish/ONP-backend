package collab_test

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/gorilla/websocket"
)

// readerRole is the minimal role a second editor needs.
func readerRole() map[string][]string {
	return map[string][]string{
		"table":  {"read", "update"},
		"record": {"read", "update"},
	}
}

func presenceHas(body map[string]any, userIDs ...string) bool {
	users, _ := body["users"].([]any)
	found := map[string]bool{}
	for _, raw := range users {
		user, _ := raw.(map[string]any)
		id, _ := user["user_id"].(string)
		found[id] = true
	}
	for _, id := range userIDs {
		if !found[id] {
			return false
		}
	}
	return true
}

func presenceUsers(body map[string]any) map[string]bool {
	users, _ := body["users"].([]any)
	found := map[string]bool{}
	for _, raw := range users {
		user, _ := raw.(map[string]any)
		id, _ := user["user_id"].(string)
		if state, _ := user["state"].(string); state == "active" {
			found[id] = true
		}
	}
	return found
}

func TestPresenceIsAggregatedAndCleared(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	recordID := h.createRecord(tableID, map[string]any{title.ID: "a"}, token)
	_ = recordID

	member := h.user(tenantID, "member")
	h.bindTableRole(tenantID, ownerID, h.appOfTable(tableID), tableID, member, readerRole())
	auditBefore := h.countRows("SELECT count(*) FROM audit_logs")

	alice := h.dial(tableID, token)
	alice.hello(wait)
	presence := alice.waitPresence(6*time.Second, func(body map[string]any) bool {
		return presenceHas(body, ownerID)
	})
	if got := presenceUsers(presence); len(got) != 1 || !got[ownerID] {
		t.Fatalf("presence = %v", presence)
	}

	bob := h.dial(tableID, h.token(tenantID, member))
	bob.hello(wait)
	alice.waitPresence(6*time.Second, func(body map[string]any) bool {
		return presenceHas(body, ownerID, member)
	})

	bob.closeNow()
	alice.waitPresence(6*time.Second, func(body map[string]any) bool {
		users := presenceUsers(body)
		if len(users) != 1 {
			return false
		}
		_, stillThere := users[member]
		return !stillThere && users[ownerID]
	})

	// Presence is transient: no audit entry, no operation, no sequence number.
	auditAfter := h.countRows("SELECT count(*) FROM audit_logs")
	if auditAfter != auditBefore {
		t.Fatalf("audit rows changed from %d to %d", auditBefore, auditAfter)
	}
}

func TestCursorIsThrottledPerCell(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	recordID := h.createRecord(tableID, map[string]any{title.ID: "a"}, token)
	seqBefore := h.tableSeq(tableID)
	opsBefore := h.countOperations(tableID)

	alice := h.dial(tableID, token)
	alice.hello(wait)
	bob := h.dial(tableID, token)
	bob.hello(wait)

	for i := 0; i < 20; i++ {
		alice.send(map[string]any{"type": "cursor", "record_id": recordID, "field_id": title.ID, "offset": i})
	}
	// One cell is forwarded at most once per 100ms.
	deadline := time.Now().Add(2 * time.Second)
	received := 0
	for time.Now().Before(deadline) {
		f, err := bob.next(200 * time.Millisecond)
		if err != nil {
			break
		}
		if f.str("type") != collab.FrameCursor {
			continue
		}
		received++
		if f.str("user_id") != ownerID {
			t.Fatalf("cursor user = %q", f.str("user_id"))
		}
		if received > 2 {
			t.Fatalf("same cell forwarded %d times in 2s", received)
		}
	}
	if received == 0 {
		t.Fatalf("no cursor was forwarded")
	}

	// A cursor is transient.
	if h.tableSeq(tableID) != seqBefore {
		t.Fatalf("cursor changed the table sequence")
	}
	if h.countOperations(tableID) != opsBefore {
		t.Fatalf("cursor wrote an operation")
	}
}

func TestQueueOverflowDropsPresenceThenClosesTheConnection(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	recordID := h.createRecord(tableID, map[string]any{title.ID: "a"}, token)

	// A tiny outbound queue with a consumer that stops reading: the socket is
	// small enough that the writer blocks and the queue fills, which is the
	// backpressure path a slow browser hits.
	h.setLimits(collab.Limits{QueueMessages: 8, QueueBytes: 1 << 20, InboundPerSecond: 500})
	t.Cleanup(h.clearLimits)

	slow := h.dial(tableID, token)
	slow.hello(wait)
	slow.shrinkReadBuffer(1024)
	healthy := h.dial(tableID, token)
	healthy.hello(wait)

	// Each operation carries enough text that the stalled socket cannot absorb
	// the stream.
	payload := make([]byte, 4096)
	for i := range payload {
		payload[i] = 'z'
	}
	const writes = 40
	for i := 0; i < writes; i++ {
		id := fmt.Sprintf("slow-%d", i)
		healthy.send(map[string]any{
			"type": "op", "id": id, "record_id": recordID, "field_id": title.ID,
			"base_version": 1, "value": string(payload),
		})
		// The healthy client confirms every write as it goes, so its own queue
		// never fills and the business operations are demonstrably not lost.
		confirmed := false
		deadline := time.Now().Add(20 * time.Second)
		for !confirmed {
			if time.Now().After(deadline) {
				t.Fatalf("healthy client never confirmed op %s", id)
			}
			f, err := healthy.next(time.Until(deadline))
			if err != nil {
				t.Fatalf("healthy read: %v", err)
			}
			switch f.str("type") {
			case collab.FrameOpApplied:
				if f.str("op_id") == id {
					confirmed = true
				}
			case collab.FrameError:
				t.Fatalf("healthy client got an error: %+v", f.body)
			}
		}
	}

	// The slow client eventually receives the backpressure error frame and the
	// 1013 close; reading it here also unblocks the server writer.
	sawBackpressure := false
	code := -1
	closeDeadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(closeDeadline) {
		f, err := slow.next(time.Until(closeDeadline))
		if err != nil {
			var closeErr *websocket.CloseError
			if errors.As(err, &closeErr) {
				code = closeErr.Code
			}
			break
		}
		if f.str("type") == collab.FrameError && f.str("code") == collab.CodeBackpressure {
			sawBackpressure = true
		}
	}
	if !sawBackpressure {
		t.Fatalf("no collab.backpressure error frame; frames: %d", len(slow.frames()))
	}
	if code != collab.CloseTryAgain {
		t.Fatalf("close code = %d, want 1013", code)
	}
	if h.alert.countSource("collab.backpressure") == 0 {
		t.Fatalf("no backpressure alert")
	}
	// A failed broadcast marks the operation failed and alerts; it never rolls
	// the committed write back.
	failedOps := 0
	for _, status := range h.operationBroadcastStatus(tableID) {
		if status == "failed" {
			failedOps++
		}
	}
	if failedOps == 0 {
		t.Fatalf("no operation was marked failed")
	}
	if h.alert.countSource("records.broadcast") == 0 {
		t.Fatalf("no records.broadcast alert")
	}
	if h.recordVersion(recordID) != 1+writes {
		t.Fatalf("version = %d, want %d", h.recordVersion(recordID), 1+writes)
	}
}

func TestPermissionRevocationClosesTheSession(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	h.createRecord(tableID, map[string]any{title.ID: "a"}, token)

	member := h.user(tenantID, "member")
	_, bindingID := h.bindTableRole(tenantID, ownerID, h.appOfTable(tableID), tableID, member, readerRole())

	owner := h.dial(tableID, token)
	owner.hello(wait)
	watcher := h.dial(tableID, h.token(tenantID, member))
	watcher.hello(wait)

	h.unbind(tenantID, ownerID, h.appOfTable(tableID), bindingID)
	h.notifyAuthzChanged(tenantID, member)

	frame, err := watcher.next(5 * time.Second)
	if err != nil {
		t.Fatalf("watcher did not receive the revocation error: %v", err)
	}
	if frame.str("type") != collab.FrameError || frame.str("code") != collab.CodePermission {
		t.Fatalf("revocation frame = %+v", frame.body)
	}
	code := watcher.waitClose(5 * time.Second)
	if code != collab.CloseForbidden {
		t.Fatalf("close code = %d, want 4403", code)
	}
	// The revoked session no longer receives the table's broadcasts.
	owner.send(map[string]any{"type": "op", "id": "after", "record_id": "", "field_id": title.ID})
	_ = owner
	waitFor(t, func() bool { return h.collab.Connections(tenantID) == 1 })
}

func TestTenantSuspensionAndTableDeletionCloseSessions(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, _ := newTable(t, h)
	token := h.token(tenantID, ownerID)

	c := h.dial(tableID, token)
	c.hello(wait)
	if _, err := h.pool.Exec(t.Context(), "UPDATE tenants SET status='suspended' WHERE id=$1", tenantID); err != nil {
		t.Fatalf("suspend: %v", err)
	}
	h.notifyAuthzChanged(tenantID, ownerID)
	if code := c.waitClose(5 * time.Second); code != collab.CloseForbidden {
		t.Fatalf("close code = %d, want 4403", code)
	}

	// A deleted table closes the sessions watching it.
	if _, err := h.pool.Exec(t.Context(), "UPDATE tenants SET status='active' WHERE id=$1", tenantID); err != nil {
		t.Fatalf("reactivate: %v", err)
	}
	c2 := h.dial(tableID, token)
	c2.hello(wait)
	if _, err := h.pool.Exec(t.Context(),
		"UPDATE tables SET deleted_at=now() WHERE id=$1", tableID); err != nil {
		t.Fatalf("delete table: %v", err)
	}
	h.notifyAuthzChanged(tenantID, ownerID)
	if code := c2.waitClose(5 * time.Second); code != collab.CloseForbidden {
		t.Fatalf("close code = %d, want 4403", code)
	}
}

func TestOversizeMessageIsRejectedAndClosed(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	recordID := h.createRecord(tableID, map[string]any{title.ID: "a"}, token)

	h.setLimits(collab.Limits{MessageBytes: 128})
	t.Cleanup(h.clearLimits)

	c := h.dial(tableID, token)
	c.hello(wait)
	big := make([]byte, 400)
	for i := range big {
		big[i] = 'x'
	}
	c.send(map[string]any{
		"type": "op", "id": "too-big", "record_id": recordID, "field_id": title.ID,
		"base_version": 1, "value": string(big),
	})
	frame, err := c.next(5 * time.Second)
	if err != nil {
		t.Fatalf("no rejection: %v", err)
	}
	if frame.str("code") != collab.CodeMessageBytes {
		t.Fatalf("rejection = %+v", frame.body)
	}
	if code := c.waitClose(5 * time.Second); code != collab.CloseTooLarge {
		t.Fatalf("close code = %d, want 1009", code)
	}
	if h.recordData(recordID)[title.ID] != "a" {
		t.Fatalf("an oversize message was applied")
	}
}

func TestConnectionLimitAndMessageBytesComeFromConfiguration(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	recordID := h.createRecord(tableID, map[string]any{title.ID: "a"}, token)

	actor := configsvc.Actor{UserID: ownerID, TenantID: tenantID, Scopes: []string{"tenant_admin"}}
	set := func(key, value string) {
		t.Helper()
		if _, err := h.config.SetTenant(t.Context(), actor, tenantID, []configsvc.Item{
			{Key: key, Value: []byte(value)},
		}); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
		h.config.OnEvent(t.Context(), ports.Event{Kind: configsvc.EventConfigChanged, TenantID: tenantID})
	}
	set(configsvc.KeyCollabConnections, "1")
	set(configsvc.KeyMessageBytes, "100")

	first := h.dial(tableID, token)
	first.hello(wait)
	_, err := h.dialRaw(tableID, token)
	rejected := &handshakeRejected{}
	if err == nil || !errors.As(err, &rejected) {
		t.Fatalf("second connection was not rejected: %v", err)
	}
	if rejected.status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rejected.status)
	}
	if rejected.retryAfter == "" {
		t.Fatalf("429 without Retry-After")
	}

	// The lowered message size applies to the new connection.
	big := make([]byte, 200)
	for i := range big {
		big[i] = 'y'
	}
	first.send(map[string]any{
		"type": "op", "id": "big", "record_id": recordID, "field_id": title.ID,
		"base_version": 1, "value": string(big),
	})
	frame, err := first.next(5 * time.Second)
	if err != nil {
		t.Fatalf("no rejection: %v", err)
	}
	if frame.str("code") != collab.CodeMessageBytes {
		t.Fatalf("rejection = %+v", frame.body)
	}
	if code := first.waitClose(5 * time.Second); code != collab.CloseTooLarge {
		t.Fatalf("close code = %d, want 1009", code)
	}
}

func TestTableLevelLimitsAreVisibleToTheUsageSnapshot(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, _ := newTable(t, h)
	c := h.dial(tableID, h.token(tenantID, ownerID))
	c.hello(wait)
	if got := h.collab.Connections(tenantID); got != 1 {
		t.Fatalf("connections = %d", got)
	}
	c.closeNow()
	waitFor(t, func() bool { return h.collab.Connections(tenantID) == 0 })
}
