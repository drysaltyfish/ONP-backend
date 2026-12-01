package comments_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// setLimit overrides one tenant limit of the fixture tenant. The override is a
// tenant administrator's write, so the actor and its context carry that scope;
// the configuration write invalidates the tenant snapshot, so the next request
// resolves the new value.
func (h *harness) setLimit(f fixture, key string, value int) {
	h.t.Helper()
	scopes := []string{"tenant_admin"}
	ctx := reqctx.WithScopes(h.ctx(f.TenantID, f.OwnerID), scopes)
	actor := configsvc.Actor{UserID: f.OwnerID, TenantID: f.TenantID, Scopes: scopes}
	if _, err := h.Runtime.Config.SetTenantLimits(ctx, actor, f.TenantID, map[string]int{key: value}); err != nil {
		h.t.Fatalf("set tenant limit %s=%d: %v", key, value, err)
	}
}

// countRows counts the rows one query matches, so a rejected comment can be
// shown to leave the discussion tables untouched.
func (h *harness) countRows(query string, args ...any) int {
	h.t.Helper()
	var total int
	if err := h.Pool.QueryRow(context.Background(), query, args...).Scan(&total); err != nil {
		h.t.Fatalf("count rows: %v", err)
	}
	return total
}

// limitsAsAdmin reads the tenant's effective limit map through the admin
// endpoint as a tenant administrator. The shared do helper of the harness sends
// no scopes, and this is the only case of the slice that needs an admin actor.
func (h *harness) limitsAsAdmin(f fixture) apiResponse {
	h.t.Helper()
	path := "/v1/admin/limits?tenant_id=" + f.TenantID
	req, err := http.NewRequest(http.MethodGet, h.Server.URL+path, nil)
	if err != nil {
		h.t.Fatalf("GET %s: %v", path, err)
	}
	req.Header.Set(testutil.HeaderTenant, f.TenantID)
	req.Header.Set(testutil.HeaderUser, f.OwnerID)
	req.Header.Set(testutil.HeaderScopes, "tenant_admin")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("GET %s: %v", path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		h.t.Fatalf("read response: %v", err)
	}
	out := apiResponse{status: res.StatusCode, raw: raw}
	if len(raw) > 0 {
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			out.body = decoded
		}
	}
	return out
}

// TestMentionLimitRejectsOverCapComment pins the cap of one comment: more
// principals than limit.mentions_per_comment allows is a 422 of the request,
// decided before any principal is resolved, so the rejected comment leaves no
// comment row, no mention row, no notification row and no audit row behind.
func TestMentionLimitRejectsOverCapComment(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	h.setLimit(f, configsvc.KeyMentionsPerComment, 2)
	members := make([]string, 0, 3)
	for _, name := range []string{"one", "two", "three"} {
		member := h.user(f.TenantID, name)
		h.bindRole(f, member, map[string][]string{"table": {"read"}, "record": {"read"}})
		members = append(members, member)
	}

	res := h.postComment(f, f.OwnerID, map[string]any{
		"body":     "@三个人 看一下",
		"mentions": members,
	})
	if res.status != http.StatusUnprocessableEntity || res.code() != "limit.mention_count_exceeded" {
		t.Fatalf("over-cap comment = %d %q %s, want 422 limit.mention_count_exceeded", res.status, res.code(), res.raw)
	}
	details := res.details()
	if got, _ := details["current"].(float64); got != 3 {
		t.Fatalf("details.current = %v, want 3: %s", details["current"], res.raw)
	}
	if got, _ := details["limit"].(float64); got != 2 {
		t.Fatalf("details.limit = %v, want 2: %s", details["limit"], res.raw)
	}
	if got, _ := details["resource"].(string); got != configsvc.KeyMentionsPerComment {
		t.Fatalf("details.resource = %v, want %s: %s", details["resource"], configsvc.KeyMentionsPerComment, res.raw)
	}

	if got := h.countRows("SELECT count(*) FROM comments WHERE record_id=$1", f.RecordID); got != 0 {
		t.Fatalf("comments of a rejected request = %d, want 0", got)
	}
	if got := h.countRows("SELECT count(*) FROM mentions WHERE comment_id IN (SELECT id FROM comments WHERE record_id=$1)", f.RecordID); got != 0 {
		t.Fatalf("mention rows of a rejected request = %d, want 0", got)
	}
	if got := h.countRows("SELECT count(*) FROM notifications WHERE tenant_id=$1", f.TenantID); got != 0 {
		t.Fatalf("notification rows of a rejected request = %d, want 0", got)
	}
	if got := h.auditCount(f.TenantID, "comment.create"); got != 0 {
		t.Fatalf("comment.create audit rows of a rejected request = %d, want 0", got)
	}
	if got := h.auditCount(f.TenantID, "comment.mention"); got != 0 {
		t.Fatalf("comment.mention audit rows of a rejected request = %d, want 0", got)
	}
}

// TestMentionLimitCountsExpandedGroupMembers pins the fan-out semantic of the
// cap: a group mention is charged one slot per member it expands to, so the
// named group plus its three members is four slots and a cap of three refuses
// it. A group of two readable members fits the same cap and produces one group
// mention row and two notifications.
func TestMentionLimitCountsExpandedGroupMembers(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	h.setLimit(f, configsvc.KeyMentionsPerComment, 3)

	blind := make([]string, 0, 3)
	for _, name := range []string{"b1", "b2", "b3"} {
		blind = append(blind, h.user(f.TenantID, name))
	}
	tooLarge := h.group(f.TenantID, blind...)
	res := h.postComment(f, f.OwnerID, map[string]any{
		"body":     "@小组 看一下",
		"mentions": []string{tooLarge},
	})
	if res.status != http.StatusUnprocessableEntity || res.code() != "limit.mention_count_exceeded" {
		t.Fatalf("over-cap group mention = %d %q %s, want 422 limit.mention_count_exceeded", res.status, res.code(), res.raw)
	}
	details := res.details()
	if got, _ := details["current"].(float64); got != 4 {
		t.Fatalf("details.current = %v, want 4 (the group plus three members): %s", details["current"], res.raw)
	}
	if got, _ := details["limit"].(float64); got != 3 {
		t.Fatalf("details.limit = %v, want 3: %s", details["limit"], res.raw)
	}
	if got := h.countRows("SELECT count(*) FROM mentions WHERE principal_id=$1", tooLarge); got != 0 {
		t.Fatalf("mention rows of a rejected group = %d, want 0", got)
	}
	if got := h.countRows("SELECT count(*) FROM notifications WHERE tenant_id=$1", f.TenantID); got != 0 {
		t.Fatalf("notification rows of a rejected group = %d, want 0", got)
	}

	readers := make([]string, 0, 2)
	for _, name := range []string{"r1", "r2"} {
		member := h.user(f.TenantID, name)
		h.bindRole(f, member, map[string][]string{"table": {"read"}, "record": {"read"}})
		readers = append(readers, member)
	}
	group := h.group(f.TenantID, readers...)
	ok := h.postComment(f, f.OwnerID, map[string]any{
		"body":     "@两人组 确认一下",
		"mentions": []string{group},
	})
	if ok.status != http.StatusCreated {
		t.Fatalf("group of two under the cap = %d %s, want 201", ok.status, ok.raw)
	}
	if got := h.countRows("SELECT count(*) FROM mentions WHERE principal_id=$1", group); got != 1 {
		t.Fatalf("group mention rows = %d, want 1", got)
	}
	if got := h.countRows("SELECT count(*) FROM notifications WHERE tenant_id=$1", f.TenantID); got != 2 {
		t.Fatalf("notifications of a two-member group = %d, want 2", got)
	}
}

// TestMentionLimitKeyIsVisibleInAdminLimits keeps the new cap in the same place
// as every other limit: a registered key, visible and overridable through the
// tenant administrator's limit view.
func TestMentionLimitKeyIsVisibleInAdminLimits(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	res := h.limitsAsAdmin(f)
	if res.status != http.StatusOK {
		t.Fatalf("admin limits = %d %s, want 200", res.status, res.raw)
	}
	if got, _ := res.body[configsvc.KeyMentionsPerComment].(float64); got != 50 {
		t.Fatalf("admin limits %s = %v, want the registered default 50: %s",
			configsvc.KeyMentionsPerComment, res.body[configsvc.KeyMentionsPerComment], res.raw)
	}
}
