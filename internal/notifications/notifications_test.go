package notifications_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/notifications"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.Or(nil)

// harness is the shared stack plus the notification fixtures. The fixtures live
// in this file rather than in a *harness*_test.go because one test file uses
// them: the shared-harness surface stays what the other packages measure.
type harness struct {
	t testing.TB
	*testutil.Stack
	tenantID string
	appID    string
	tableID  string
	recordID string
	userID   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	stack := testutil.NewStack(t)
	tenant := stack.Seed().NewTenant()
	app := tenant.App()
	table := app.Table()
	record := table.Record(map[string]any{data.PrimaryFieldName: "记录一"})
	return &harness{
		t: t, Stack: stack, tenantID: tenant.TenantID, appID: app.AppID,
		tableID: table.TableID(), recordID: record.RecordID, userID: tenant.UserID,
	}
}

// member creates one tenant member: the inbox belongs to a user, and a second
// user is what makes "only my own rows" observable.
func (h *harness) member(username string) string {
	h.t.Helper()
	id := testIDs.New()
	now := time.Now().UTC()
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO users (id, tenant_id, username, email, status, password_hash, scopes, auth_epoch, created_at, updated_at) "+
			"VALUES ($1,$2,$3,$4,'active','x','{}'::text[],0,$5,$5)",
		id, h.tenantID, username, username+"-"+id+"@example.test", now); err != nil {
		h.t.Fatalf("create user %s: %v", username, err)
	}
	return id
}

// comment inserts one active comment row, the resource a mention notification
// points at. A comment has a foreign key to its table, so the fixture goes
// through the seeded table instead of inventing an id.
func (h *harness) comment(authorID string) string {
	h.t.Helper()
	id := testIDs.New()
	now := time.Now().UTC()
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO comments (id, tenant_id, app_id, table_id, record_id, author_id, body, mentions, created_at, updated_at) "+
			"VALUES ($1,$2,$3,$4,$5,$6,$7,'[]'::jsonb,$8,$8)",
		id, h.tenantID, h.appID, h.tableID, h.recordID, authorID, "评论", now); err != nil {
		h.t.Fatalf("create comment: %v", err)
	}
	return id
}

// deliver writes the mention notifications of one comment through the delivery
// seam the comment slice calls, inside its own transaction.
func (h *harness) deliver(actorID, commentID string, userIDs ...string) {
	h.t.Helper()
	mentions := make([]notifications.Mention, 0, len(userIDs))
	for _, userID := range userIDs {
		mentions = append(mentions, notifications.Mention{
			TenantID: h.tenantID, UserID: userID, ActorID: actorID,
			CommentID: commentID, RecordID: h.recordID, TableID: h.tableID, AppID: h.appID,
		})
	}
	err := db.InTx(context.Background(), h.Pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return h.Runtime.Notifications.Deliver(context.Background(), tx, mentions)
	})
	if err != nil {
		h.t.Fatalf("deliver notifications: %v", err)
	}
}

// --- HTTP helpers ---

type apiResponse struct {
	status int
	body   map[string]any
	raw    []byte
}

func (r apiResponse) code() string {
	envelope, _ := r.body["error"].(map[string]any)
	code, _ := envelope["code"].(string)
	return code
}

func (r apiResponse) items() []any {
	items, _ := r.body["items"].([]any)
	return items
}

func (r apiResponse) item(i int) map[string]any {
	items := r.items()
	if i >= len(items) {
		return map[string]any{}
	}
	value, _ := items[i].(map[string]any)
	return value
}

func (h *harness) do(method, path, user string, body any) apiResponse {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal request: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, h.Server.URL+path, reader)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(testutil.HeaderTenant, h.tenantID)
	req.Header.Set(testutil.HeaderUser, user)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		h.t.Fatalf("read response: %v", err)
	}
	out := apiResponse{status: res.StatusCode, raw: raw}
	if len(bytes.TrimSpace(raw)) > 0 {
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			out.body = decoded
		}
	}
	return out
}

func (h *harness) list(user, query string) apiResponse {
	path := "/v1/notifications"
	if query != "" {
		path += "?" + query
	}
	return h.do(http.MethodGet, path, user, nil)
}

func (h *harness) markRead(user string, ids ...string) apiResponse {
	return h.do(http.MethodPost, "/v1/notifications:read", user, map[string]any{"ids": ids})
}

func (h *harness) auditCount(action string) int {
	h.t.Helper()
	var total int
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM audit_logs WHERE tenant_id=$1 AND action=$2", h.tenantID, action).Scan(&total); err != nil {
		h.t.Fatalf("count audit rows: %v", err)
	}
	return total
}

// The inbox lists the caller's notifications newest first, filters by unread
// and pages by offset. The unread count is the total of the filtered page, so a
// client does not need a second endpoint.
func TestListFiltersAndPages(t *testing.T) {
	h := newHarness(t)
	author := h.userID
	commentOne := h.comment(author)
	commentTwo := h.comment(author)
	commentThree := h.comment(author)
	h.deliver(author, commentOne, h.userID)
	h.deliver(author, commentTwo, h.userID)
	h.deliver(author, commentThree, h.userID)

	all := h.list(h.userID, "")
	if all.status != http.StatusOK {
		t.Fatalf("list = %d %s", all.status, all.raw)
	}
	if len(all.items()) != 3 {
		t.Fatalf("items = %d, want 3: %s", len(all.items()), all.raw)
	}
	if total, _ := all.body["total"].(float64); total != 3 {
		t.Fatalf("total = %v, want 3", all.body["total"])
	}
	// Newest first: the last delivered notification leads the inbox.
	if got, _ := all.item(0)["resource_id"].(string); got != commentThree {
		t.Fatalf("first item = %q, want the newest comment %q", got, commentThree)
	}
	if got, _ := all.item(2)["resource_id"].(string); got != commentOne {
		t.Fatalf("last item = %q, want the oldest comment %q", got, commentOne)
	}

	page := h.list(h.userID, "limit=1&offset=1")
	if page.status != http.StatusOK || len(page.items()) != 1 {
		t.Fatalf("offset page = %d %s", page.status, page.raw)
	}
	if got, _ := page.item(0)["resource_id"].(string); got != commentTwo {
		t.Fatalf("offset page = %q, want the second newest %q", got, commentTwo)
	}
	if total, _ := page.body["total"].(float64); total != 3 {
		t.Fatalf("page total = %v, want the unpaged total 3", page.body["total"])
	}

	cursor := h.list(h.userID, "cursor=abc")
	if cursor.status != http.StatusUnprocessableEntity || cursor.code() != "pagination.cursor_unsupported" {
		t.Fatalf("cursor page = %d %s, want 422 pagination.cursor_unsupported", cursor.status, cursor.raw)
	}
}

// Marking a notification read lowers the unread count and keeps the row in the
// full inbox. The flag is idempotent: a second call changes nothing and writes
// no second audit entry.
func TestMarkReadIsIdempotent(t *testing.T) {
	h := newHarness(t)
	author := h.userID
	comment := h.comment(author)
	h.deliver(author, comment, h.userID)

	unread := h.list(h.userID, "unread_only=true")
	if unread.status != http.StatusOK {
		t.Fatalf("unread list = %d %s", unread.status, unread.raw)
	}
	if total, _ := unread.body["total"].(float64); total != 1 {
		t.Fatalf("unread total = %v, want 1", unread.body["total"])
	}
	id, _ := unread.item(0)["id"].(string)

	first := h.markRead(h.userID, id)
	if first.status != http.StatusNoContent {
		t.Fatalf("mark read = %d %s, want 204", first.status, first.raw)
	}
	second := h.markRead(h.userID, id)
	if second.status != http.StatusNoContent {
		t.Fatalf("repeated mark read = %d %s, want 204", second.status, second.raw)
	}

	unread = h.list(h.userID, "unread_only=true")
	if total, _ := unread.body["total"].(float64); total != 0 {
		t.Fatalf("unread total after read = %v, want 0", unread.body["total"])
	}
	all := h.list(h.userID, "")
	if total, _ := all.body["total"].(float64); total != 1 {
		t.Fatalf("total after read = %v, want the row to stay in the inbox", all.body["total"])
	}
	if _, ok := all.item(0)["read_at"].(string); !ok {
		t.Fatalf("read_at is missing after marking read: %s", all.raw)
	}
	if got := h.auditCount("notification.read"); got != 1 {
		t.Fatalf("notification.read audit rows = %d, want exactly one for two calls", got)
	}
}

// The inbox is personal: an id of another user is the same 404 as a missing one,
// and the other user's row stays unread.
func TestReadForeignNotificationNotFound(t *testing.T) {
	h := newHarness(t)
	author := h.userID
	other := h.member("other")
	comment := h.comment(author)
	h.deliver(author, comment, other)

	foreign := h.list(other, "")
	if len(foreign.items()) != 1 {
		t.Fatalf("other inbox = %d %s, want 1", len(foreign.items()), foreign.raw)
	}
	id, _ := foreign.item(0)["id"].(string)

	res := h.markRead(h.userID, id)
	if res.status != http.StatusNotFound || res.code() != "resource.not_found" {
		t.Fatalf("marking a foreign notification = %d %s, want 404 resource.not_found", res.status, res.raw)
	}
	stillUnread := h.list(other, "unread_only=true")
	if total, _ := stillUnread.body["total"].(float64); total != 1 {
		t.Fatalf("the foreign notification must stay unread: %s", stillUnread.raw)
	}

	// A missing id is the same answer, and an empty set is a validation failure.
	missing := h.markRead(h.userID, testIDs.New())
	if missing.status != http.StatusNotFound || missing.code() != "resource.not_found" {
		t.Fatalf("marking a missing notification = %d %s, want 404", missing.status, missing.raw)
	}
	empty := h.markRead(h.userID)
	if empty.status != http.StatusUnprocessableEntity || empty.code() != "validation.invalid" {
		t.Fatalf("marking nothing = %d %s, want 422 validation.invalid", empty.status, empty.raw)
	}
}

// A notification outlives the comment it points at: the row stays in the inbox
// as history, but the list marks the resource as deleted so a client does not
// offer to open it.
func TestDeletedCommentIsMarked(t *testing.T) {
	h := newHarness(t)
	author := h.userID
	kept := h.comment(author)
	deleted := h.comment(author)
	h.deliver(author, kept, h.userID)
	h.deliver(author, deleted, h.userID)
	if _, err := h.Pool.Exec(t.Context(),
		"UPDATE comments SET deleted_at=now() WHERE id=$1", deleted); err != nil {
		t.Fatalf("soft delete comment: %v", err)
	}

	list := h.list(h.userID, "")
	if list.status != http.StatusOK {
		t.Fatalf("list = %d %s", list.status, list.raw)
	}
	if total, _ := list.body["total"].(float64); total != 2 {
		t.Fatalf("total after a soft-deleted comment = %v, want 2", list.body["total"])
	}
	for i := 0; i < 2; i++ {
		item := list.item(i)
		resource, _ := item["resource_id"].(string)
		deletedFlag, _ := item["resource_deleted"].(bool)
		switch resource {
		case deleted:
			if !deletedFlag {
				t.Fatalf("resource_deleted = false for a deleted comment: %s", list.raw)
			}
		case kept:
			if deletedFlag {
				t.Fatalf("resource_deleted = true for an active comment: %s", list.raw)
			}
		default:
			t.Fatalf("unexpected notification %q: %s", resource, list.raw)
		}
	}
}
