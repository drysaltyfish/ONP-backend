package comments_test

import (
	"context"
	"net/http"
	"testing"
	"time"
)

// A comment that names a user who may read the record stores the mention as
// notified and produces exactly one notification for that user. The body keeps
// the plain text: a mention is structure beside the discussion, never a
// rewrite of it.
func TestMentionNotifiesReadableUser(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	member := h.user(f.TenantID, "member")
	h.bindRole(f, member, map[string][]string{
		"table":  {"read", "comment:create"},
		"record": {"read"},
	})

	res := h.postComment(f, f.OwnerID, map[string]any{
		"body":     "@member 看一下这条记录",
		"mentions": []string{member},
	})
	if res.status != http.StatusCreated {
		t.Fatalf("create comment = %d %s", res.status, res.raw)
	}
	commentID, _ := res.body["id"].(string)

	list := h.listNotifications(f.TenantID, member, "")
	if list.status != http.StatusOK {
		t.Fatalf("list notifications = %d %s", list.status, list.raw)
	}
	if len(list.items()) != 1 {
		t.Fatalf("notifications = %d, want 1: %s", len(list.items()), list.raw)
	}
	if total, _ := list.body["total"].(float64); total != 1 {
		t.Fatalf("total = %v, want 1", list.body["total"])
	}
	item := list.item(0)
	if got, _ := item["kind"].(string); got != "mention" {
		t.Fatalf("kind = %q, want mention: %s", got, list.raw)
	}
	if got, _ := item["actor_id"].(string); got != f.OwnerID {
		t.Fatalf("actor_id = %q, want the comment author %q", got, f.OwnerID)
	}
	if got, _ := item["resource_type"].(string); got != "comment" {
		t.Fatalf("resource_type = %q, want comment", got)
	}
	if got, _ := item["resource_id"].(string); got != commentID {
		t.Fatalf("resource_id = %q, want the comment %q", got, commentID)
	}
	if _, read := item["read_at"]; read {
		t.Fatalf("a fresh notification must be unread: %s", list.raw)
	}
	payload, _ := item["payload"].(map[string]any)
	if got, _ := payload["record_id"].(string); got != f.RecordID {
		t.Fatalf("payload.record_id = %q, want %q", got, f.RecordID)
	}
	if _, ok := item["created_at"].(string); !ok {
		t.Fatalf("created_at is missing: %s", list.raw)
	}

	// The mention row is the structural record of the @: notified because the
	// recipient could read the record.
	var notified bool
	if err := h.Pool.QueryRow(t.Context(),
		"SELECT notified FROM mentions WHERE comment_id=$1 AND principal_type='user' AND principal_id=$2",
		commentID, member).Scan(&notified); err != nil {
		t.Fatalf("read mention row: %v", err)
	}
	if !notified {
		t.Fatalf("mentions.notified = false, want true for a readable recipient")
	}
	if got := h.auditCount(f.TenantID, "comment.mention"); got != 1 {
		t.Fatalf("comment.mention audit rows = %d, want 1", got)
	}
}

// A mention of a same-tenant user without read permission is stored but never
// delivered: notified stays false, the inbox stays empty, the body keeps the
// plain text and the audit entry reports the refusal.
func TestMentionWithoutReadPermissionIsNotNotified(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	outsider := h.user(f.TenantID, "outsider")

	res := h.postComment(f, f.OwnerID, map[string]any{
		"body":     "@outsider 你看不到这条",
		"mentions": []string{outsider},
	})
	if res.status != http.StatusCreated {
		t.Fatalf("create comment = %d %s", res.status, res.raw)
	}
	commentID, _ := res.body["id"].(string)
	if got, _ := res.body["body"].(string); got != "@outsider 你看不到这条" {
		t.Fatalf("body = %q, want the plain text unchanged", got)
	}
	if mentions, ok := res.body["mentions"].([]any); !ok || len(mentions) != 1 || mentions[0] != outsider {
		t.Fatalf("mentions = %v, want the supplied id echoed", res.body["mentions"])
	}

	list := h.listNotifications(f.TenantID, outsider, "")
	if list.status != http.StatusOK {
		t.Fatalf("list notifications = %d %s", list.status, list.raw)
	}
	if len(list.items()) != 0 {
		t.Fatalf("notifications of a reader-less mention = %d, want 0: %s", len(list.items()), list.raw)
	}

	var notified bool
	if err := h.Pool.QueryRow(t.Context(),
		"SELECT notified FROM mentions WHERE comment_id=$1 AND principal_id=$2",
		commentID, outsider).Scan(&notified); err != nil {
		t.Fatalf("read mention row: %v", err)
	}
	if notified {
		t.Fatalf("mentions.notified = true, want false for a principal that cannot read the record")
	}
	if got := h.auditCount(f.TenantID, "comment.mention"); got != 1 {
		t.Fatalf("comment.mention audit rows = %d, want 1", got)
	}
}

// A group mention expands to its members, and each member is judged on its own
// read permission: the members that may read the record are notified, the rest
// are not. The group mention row is notified when at least one member was.
func TestMentionExpandsGroups(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	reader := h.user(f.TenantID, "reader")
	h.bindRole(f, reader, map[string][]string{
		"table":  {"read", "comment:create"},
		"record": {"read"},
	})
	blind := h.user(f.TenantID, "blind")
	group := h.group(f.TenantID, reader, blind)

	res := h.postComment(f, f.OwnerID, map[string]any{
		"body":     "@小组 请确认",
		"mentions": []string{group},
	})
	if res.status != http.StatusCreated {
		t.Fatalf("create comment = %d %s", res.status, res.raw)
	}
	commentID, _ := res.body["id"].(string)

	readable := h.listNotifications(f.TenantID, reader, "")
	if readable.status != http.StatusOK || len(readable.items()) != 1 {
		t.Fatalf("notifications of the readable member = %d %s, want 1", readable.status, readable.raw)
	}
	blindList := h.listNotifications(f.TenantID, blind, "")
	if blindList.status != http.StatusOK || len(blindList.items()) != 0 {
		t.Fatalf("notifications of the member without read permission = %d %s, want 0", blindList.status, blindList.raw)
	}

	var notified bool
	if err := h.Pool.QueryRow(t.Context(),
		"SELECT notified FROM mentions WHERE comment_id=$1 AND principal_type='group' AND principal_id=$2",
		commentID, group).Scan(&notified); err != nil {
		t.Fatalf("read group mention row: %v", err)
	}
	if !notified {
		t.Fatalf("group mention notified = false, want true when one member was notified")
	}

	// A group whose members can all be expanded but none may read the record is
	// stored as a non-notified mention, not dropped.
	lonely := h.group(f.TenantID, blind)
	second := h.postComment(f, f.OwnerID, map[string]any{
		"body":     "@另一个小组",
		"mentions": []string{lonely},
	})
	if second.status != http.StatusCreated {
		t.Fatalf("create second comment = %d %s", second.status, second.raw)
	}
	secondID, _ := second.body["id"].(string)
	if err := h.Pool.QueryRow(t.Context(),
		"SELECT notified FROM mentions WHERE comment_id=$1 AND principal_id=$2",
		secondID, lonely).Scan(&notified); err != nil {
		t.Fatalf("read second group mention row: %v", err)
	}
	if notified {
		t.Fatalf("group mention notified = true, want false when no member may read the record")
	}
}

// A group is a tenant object: a group id of another tenant is not a mention at
// all, so nothing is stored and nothing is notified.
func TestMentionIgnoresForeignGroup(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	other := h.fixture()
	foreignMember := h.user(other.TenantID, "foreigner")
	h.bindRole(other, foreignMember, map[string][]string{"table": {"read"}, "record": {"read"}})
	foreign := h.group(other.TenantID, foreignMember)

	res := h.postComment(f, f.OwnerID, map[string]any{
		"body":     "@外组",
		"mentions": []string{foreign},
	})
	if res.status != http.StatusCreated {
		t.Fatalf("create comment = %d %s", res.status, res.raw)
	}
	commentID, _ := res.body["id"].(string)
	if list := h.listNotifications(other.TenantID, foreignMember, ""); len(list.items()) != 0 {
		t.Fatalf("a foreign group mention must not notify: %s", list.raw)
	}
	var stored int
	if err := h.Pool.QueryRow(t.Context(),
		"SELECT count(*) FROM mentions WHERE comment_id=$1", commentID).Scan(&stored); err != nil {
		t.Fatalf("count mention rows: %v", err)
	}
	if stored != 0 {
		t.Fatalf("mention rows of a foreign group = %d, want 0", stored)
	}
}

// A mention id that is not an active user of this tenant is ignored: a missing
// id, an id of another tenant and a disabled account all leave no mention row
// and no notification, so the comment endpoint cannot be used to probe for
// accounts. The body and the echoed mentions keep the plain text.
func TestMentionIgnoresUnknownPrincipals(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	other := h.fixture()
	foreign := h.user(other.TenantID, "foreigner")
	h.bindRole(other, foreign, map[string][]string{"table": {"read"}, "record": {"read"}})
	disabled := h.user(f.TenantID, "disabled")
	h.bindRole(f, disabled, map[string][]string{
		"table":  {"read", "comment:create"},
		"record": {"read"},
	})
	if _, err := h.Pool.Exec(t.Context(), "UPDATE users SET status='disabled' WHERE id=$1", disabled); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	missing := testIDs.New()

	ids := []string{missing, foreign, disabled}
	res := h.postComment(f, f.OwnerID, map[string]any{
		"body":     "@三个人",
		"mentions": ids,
	})
	if res.status != http.StatusCreated {
		t.Fatalf("create comment = %d %s", res.status, res.raw)
	}
	commentID, _ := res.body["id"].(string)
	if mentions, ok := res.body["mentions"].([]any); !ok || len(mentions) != len(ids) {
		t.Fatalf("mentions = %v, want the supplied ids echoed", res.body["mentions"])
	}

	var stored int
	if err := h.Pool.QueryRow(t.Context(),
		"SELECT count(*) FROM mentions WHERE comment_id=$1", commentID).Scan(&stored); err != nil {
		t.Fatalf("count mention rows: %v", err)
	}
	if stored != 0 {
		t.Fatalf("mention rows of unknown principals = %d, want 0", stored)
	}
	for _, user := range []struct{ tenant, id string }{{f.TenantID, disabled}, {other.TenantID, foreign}} {
		if list := h.listNotifications(user.tenant, user.id, ""); len(list.items()) != 0 {
			t.Fatalf("notification of an unmentionable principal: %s", list.raw)
		}
	}
	if got := h.auditCount(f.TenantID, "comment.mention"); got != 0 {
		t.Fatalf("comment.mention audit rows = %d, want 0 when no principal resolves", got)
	}
}

// Read permission includes the row predicate: a mentioned user whose binding
// only covers other rows of the table is not notified, exactly like the record
// read would hide the row.
func TestMentionRespectsRowPredicate(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	outsider := h.user(f.TenantID, "outsider")
	h.bindScopedRole(f, outsider, map[string][]string{
		"table":  {"read", "comment:create"},
		"record": {"read"},
	}, map[string]any{"field": h.primaryFieldID(f), "op": "eq", "value": "不匹配"})

	res := h.postComment(f, f.OwnerID, map[string]any{
		"body":     "@outsider 只在别的行",
		"mentions": []string{outsider},
	})
	if res.status != http.StatusCreated {
		t.Fatalf("create comment = %d %s", res.status, res.raw)
	}
	commentID, _ := res.body["id"].(string)
	if list := h.listNotifications(f.TenantID, outsider, ""); len(list.items()) != 0 {
		t.Fatalf("notifications of a row-predicate miss = %d, want 0: %s", len(list.items()), list.raw)
	}
	var notified bool
	if err := h.Pool.QueryRow(t.Context(),
		"SELECT notified FROM mentions WHERE comment_id=$1 AND principal_id=$2",
		commentID, outsider).Scan(&notified); err != nil {
		t.Fatalf("read mention row: %v", err)
	}
	if notified {
		t.Fatalf("mentions.notified = true, want false for a row outside the predicate")
	}
}

// --- group fixture ---

// group creates one tenant group with the given members. Groups are written
// directly because a fixture group carries no management actor: the cases here
// exercise mention expansion, not group administration.
func (h *harness) group(tenantID string, memberIDs ...string) string {
	h.t.Helper()
	id := testIDs.New()
	now := time.Now().UTC()
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO groups (id, tenant_id, name, created_at) VALUES ($1,$2,$3,$4)",
		id, tenantID, "group-"+id, now); err != nil {
		h.t.Fatalf("create group: %v", err)
	}
	for _, member := range memberIDs {
		if _, err := h.Pool.Exec(context.Background(),
			"INSERT INTO group_members (group_id, user_id, tenant_id, joined_at) VALUES ($1,$2,$3,$4)",
			id, member, tenantID, now); err != nil {
			h.t.Fatalf("add group member: %v", err)
		}
	}
	return id
}

// --- notification HTTP helpers ---

func (h *harness) listNotifications(tenantID, userID, query string) apiResponse {
	path := "/v1/notifications"
	if query != "" {
		path += "?" + query
	}
	return h.do(http.MethodGet, path, tenantID, userID, nil)
}

func (h *harness) markNotificationsRead(tenantID, userID string, body map[string]any) apiResponse {
	return h.do(http.MethodPost, "/v1/notifications:read", tenantID, userID, body)
}
