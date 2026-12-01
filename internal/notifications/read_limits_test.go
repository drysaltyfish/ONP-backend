package notifications_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// setLimit overrides one tenant limit of the inbox fixture tenant. The
// override is a tenant administrator's write, so the actor and its context
// carry that scope; the write invalidates the tenant snapshot, so the next
// request resolves the new value.
func (h *harness) setLimit(key string, value int) {
	h.t.Helper()
	scopes := []string{"tenant_admin"}
	ctx := reqctx.WithTenantID(context.Background(), h.tenantID)
	ctx = reqctx.WithUserID(ctx, h.userID)
	ctx = reqctx.WithScopes(ctx, scopes)
	actor := configsvc.Actor{UserID: h.userID, TenantID: h.tenantID, Scopes: scopes}
	if _, err := h.Runtime.Config.SetTenantLimits(ctx, actor, h.tenantID, map[string]int{key: value}); err != nil {
		h.t.Fatalf("set tenant limit %s=%d: %v", key, value, err)
	}
}

// notificationIDs reads the caller's inbox and returns its ids, so a case can
// name every unread row of the fixture without depending on ids it never saw.
func (h *harness) notificationIDs(want int) []string {
	h.t.Helper()
	list := h.list(h.userID, "")
	if list.status != http.StatusOK || len(list.items()) != want {
		h.t.Fatalf("list inbox = %d with %d items, want %d: %s", list.status, len(list.items()), want, list.raw)
	}
	ids := make([]string, 0, want)
	for i := 0; i < want; i++ {
		id, _ := list.item(i)["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

// TestMarkReadRejectsOverCapBatch pins the ceiling of one read request: more
// ids than limit.batch_size allows is a 422, and the rejected request flips
// nothing and writes no audit row. The limit is the registered batch key every
// other bulk endpoint uses, so the inbox does not invent a second ceiling.
func TestMarkReadRejectsOverCapBatch(t *testing.T) {
	h := newHarness(t)
	author := h.userID
	for i := 0; i < 3; i++ {
		h.deliver(author, h.comment(author), h.userID)
	}
	ids := h.notificationIDs(3)
	h.setLimit(configsvc.KeyBatchSize, 2)

	res := h.markRead(h.userID, ids...)
	if res.status != http.StatusUnprocessableEntity || res.code() != "limit.batch_size_exceeded" {
		t.Fatalf("over-cap read = %d %q %s, want 422 limit.batch_size_exceeded", res.status, res.code(), res.raw)
	}
	unread := h.list(h.userID, "unread_only=true")
	if total, _ := unread.body["total"].(float64); total != 3 {
		t.Fatalf("unread after a rejected read = %v, want 3: %s", unread.body["total"], unread.raw)
	}
	if got := h.auditCount("notification.read"); got != 0 {
		t.Fatalf("notification.read audit rows of a rejected read = %d, want 0", got)
	}

	// The same set below the cap still works, so the refusal is the ceiling and
	// not a broken request shape.
	allowed := h.markRead(h.userID, ids[:2]...)
	if allowed.status != http.StatusNoContent {
		t.Fatalf("read under the cap = %d %s, want 204", allowed.status, allowed.raw)
	}
	unread = h.list(h.userID, "unread_only=true")
	if total, _ := unread.body["total"].(float64); total != 1 {
		t.Fatalf("unread after reading two = %v, want 1: %s", unread.body["total"], unread.raw)
	}
}

// TestMarkReadWritesOneBatchAuditRow pins the audit shape of the read endpoint:
// one row per call for the batch it flipped, not one row per notification. The
// business fact is "this caller read this batch"; a row per notification makes
// the highest-frequency low-value write of the system its largest audit
// producer, which is what ticket 19 removes.
func TestMarkReadWritesOneBatchAuditRow(t *testing.T) {
	h := newHarness(t)
	author := h.userID
	for i := 0; i < 3; i++ {
		h.deliver(author, h.comment(author), h.userID)
	}
	ids := h.notificationIDs(3)

	res := h.markRead(h.userID, ids...)
	if res.status != http.StatusNoContent {
		t.Fatalf("read = %d %s, want 204", res.status, res.raw)
	}
	if got := h.auditCount("notification.read"); got != 1 {
		t.Fatalf("notification.read audit rows = %d, want one for the batch of three", got)
	}
	unread := h.list(h.userID, "unread_only=true")
	if total, _ := unread.body["total"].(float64); total != 0 {
		t.Fatalf("unread after reading all = %v, want 0: %s", unread.body["total"], unread.raw)
	}
}
