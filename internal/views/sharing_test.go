package views_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/policy"
)

// Sharing surface of ticket 10: restricted visibility, the view-level binding
// and the share tokens. Every case goes through the production HTTP surface, so
// the middleware chain, the authorization layer and the record pipeline are the
// ones the product serves.

// --- helpers ---

func (h *harness) patchSharing(viewID, tenant, user string, body any) apiResponse {
	return h.do(request{method: http.MethodPatch, path: "/v1/views/" + viewID + "/sharing",
		body: body, tenant: tenant, user: user})
}

func (h *harness) getSharing(viewID, tenant, user string) apiResponse {
	return h.get("/v1/views/"+viewID+"/sharing", tenant, user)
}

func (h *harness) createToken(viewID, tenant, user string, body any) apiResponse {
	return h.do(request{method: http.MethodPost, path: "/v1/views/" + viewID + "/sharing/tokens",
		body: body, tenant: tenant, user: user})
}

func (h *harness) revokeToken(viewID, tokenID, tenant, user string) apiResponse {
	return h.do(request{method: http.MethodDelete,
		path: "/v1/views/" + viewID + "/sharing/tokens/" + tokenID, tenant: tenant, user: user})
}

func (h *harness) sharedRecords(token, tenant, user, queryString string) apiResponse {
	path := "/v1/shared/views/" + token + "/records"
	if queryString != "" {
		path += "?" + queryString
	}
	return h.get(path, tenant, user)
}

// tableReader binds a read-only role to one table: table, view and record read.
func (h *harness) tableReader(tenantID, adminID, appID, tableID, userID string) policy.Role {
	h.t.Helper()
	return h.scopedRole(tenantID, adminID, appID, tableID, userID, map[string][]string{
		"table": {"read"}, "view": {"read"}, "record": {"read"},
	}, nil, nil)
}

// viewRole creates a role and binds it to one view. The role must only declare
// view actions: a view binding never widens records.
func (h *harness) viewRole(tenantID, adminID, appID, viewID, userID string, permissions map[string][]string) (policy.Role, string) {
	h.t.Helper()
	role, err := h.Runtime.Policy.CreateRole(h.ctx(tenantID, adminID), appID, policy.RoleInput{
		Name: "view-" + testIDs.New()[17:], Permissions: permissions,
	})
	if err != nil {
		h.t.Fatalf("create view role: %v", err)
	}
	res := h.do(request{method: http.MethodPost, path: "/v1/apps/" + appID + "/role-bindings",
		body: map[string]any{
			"role_id": role.ID, "principal_type": "user", "principal_id": userID,
			"resource_type": "view", "resource_id": viewID,
		}, tenant: tenantID, user: adminID})
	if res.status != http.StatusCreated {
		h.t.Fatalf("bind view role: %d %s", res.status, res.raw)
	}
	bindingID, _ := res.body["id"].(string)
	return role, bindingID
}

func (h *harness) unbind(appID, bindingID, tenant, user string) apiResponse {
	return h.do(request{method: http.MethodDelete,
		path: "/v1/apps/" + appID + "/role-bindings/" + bindingID, tenant: tenant, user: user})
}

func (h *harness) group(tenantID, name string) string {
	h.t.Helper()
	id := testIDs.New()
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO groups (id, tenant_id, name, created_at) VALUES ($1,$2,$3,$4)",
		id, tenantID, name, time.Now().UTC()); err != nil {
		h.t.Fatalf("create group %s: %v", name, err)
	}
	return id
}

func (h *harness) join(groupID, userID, tenantID string) {
	h.t.Helper()
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO group_members (group_id, user_id, tenant_id, joined_at) VALUES ($1,$2,$3,$4)",
		groupID, userID, tenantID, time.Now().UTC()); err != nil {
		h.t.Fatalf("join group: %v", err)
	}
}

func containsView(res apiResponse, viewID string) bool {
	for _, item := range res.items() {
		view, _ := item.(map[string]any)
		if id, _ := view["id"].(string); id == viewID {
			return true
		}
	}
	return false
}

// errorMessage returns the message of the error envelope.
func errorMessage(res apiResponse) string {
	envelope, _ := res.body["error"].(map[string]any)
	message, _ := envelope["message"].(string)
	return message
}

// sameDetails compares the details of two error envelopes.
func sameDetails(left, right apiResponse) bool {
	leftDetails, _ := left.body["error"].(map[string]any)
	rightDetails, _ := right.body["error"].(map[string]any)
	leftFields, _ := leftDetails["details"].(map[string]any)
	rightFields, _ := rightDetails["details"].(map[string]any)
	return fmt.Sprint(leftFields) == fmt.Sprint(rightFields)
}

func shareTokenOf(t *testing.T, res apiResponse) (string, string) {
	t.Helper()
	token, _ := res.body["token"].(string)
	id, _ := res.body["id"].(string)
	if token == "" || id == "" {
		t.Fatalf("share token response = %s", res.raw)
	}
	return token, id
}

// newShareView creates one public grid view of the fixture table.
func (h *harness) newShareView(t *testing.T, tenant, owner, tableID, name string) string {
	t.Helper()
	res := h.createView(tableID, tenant, owner, map[string]any{"name": name, "type": "grid"})
	if res.status != http.StatusCreated {
		t.Fatalf("create view %s: %d %s", name, res.status, res.raw)
	}
	return lastID(t, res)
}

// --- restricted visibility ---

// TestRestrictedViewIsVisibleToItsSubjectsOnly pins D2.5: a restricted view is
// listed and readable for its whitelist, absent from the list of everyone else
// and a 403 view.forbidden on direct access (the caller may read views of the
// table, so existence is not the question).
func TestRestrictedViewIsVisibleToItsSubjectsOnly(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	appID, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "row-1"})
	member := h.user(tenant, "member")
	stranger := h.user(tenant, "stranger")
	h.tableReader(tenant, owner, appID, tableID, member)
	h.tableReader(tenant, owner, appID, tableID, stranger)

	viewID := h.newShareView(t, tenant, owner, tableID, "受限")
	if res := h.getView(viewID, tenant, stranger); res.status != http.StatusOK {
		t.Fatalf("a public view is readable: %d %s", res.status, res.raw)
	}

	shared := h.patchSharing(viewID, tenant, owner, map[string]any{
		"visibility": "restricted",
		"subjects":   []any{map[string]any{"type": "user", "id": member}},
	})
	if shared.status != http.StatusOK {
		t.Fatalf("restrict view: %d %s", shared.status, shared.raw)
	}
	if shared.body["visibility"] != "restricted" {
		t.Fatalf("visibility = %v, want restricted", shared.body["visibility"])
	}

	if res := h.listViews(tableID, tenant, member); !containsView(res, viewID) {
		t.Fatalf("a whitelisted user must list the restricted view: %s", res.raw)
	}
	if res := h.getView(viewID, tenant, member); res.status != http.StatusOK {
		t.Fatalf("whitelisted read: %d %s", res.status, res.raw)
	}
	if res := h.viewRecords(viewID, tenant, member, ""); res.status != http.StatusOK {
		t.Fatalf("whitelisted records: %d %s", res.status, res.raw)
	}

	if res := h.listViews(tableID, tenant, stranger); containsView(res, viewID) {
		t.Fatalf("a non-whitelisted user must not list the restricted view: %s", res.raw)
	}
	if res := h.getView(viewID, tenant, stranger); res.status != http.StatusForbidden || res.code() != "view.forbidden" {
		t.Fatalf("direct read = %d %s, want 403 view.forbidden", res.status, res.code())
	}
	if res := h.viewRecords(viewID, tenant, stranger, ""); res.status != http.StatusForbidden || res.code() != "view.forbidden" {
		t.Fatalf("direct records = %d %s, want 403 view.forbidden", res.status, res.code())
	}

	// The creator keeps the view and a manager can read the sharing state.
	if res := h.getView(viewID, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("creator read: %d %s", res.status, res.raw)
	}
	state := h.getSharing(viewID, tenant, owner)
	if state.status != http.StatusOK {
		t.Fatalf("read sharing: %d %s", state.status, state.raw)
	}
	subjects, _ := state.body["subjects"].([]any)
	if len(subjects) != 1 {
		t.Fatalf("sharing subjects = %v, want one", state.body["subjects"])
	}
}

// TestRestrictedSharingValidatesSubjects covers the whitelist rules: at least
// one subject, tenant membership for users and groups, and the same answer for
// an unknown principal and one of another tenant.
func TestRestrictedSharingValidatesSubjects(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	appID, tableID := h.workTable(tnt)
	viewID := h.newShareView(t, tenant, owner, tableID, "校验")

	if res := h.patchSharing(viewID, tenant, owner, map[string]any{"visibility": "restricted"}); res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("restricted without subjects = %d %s", res.status, res.code())
	}

	unknown := h.patchSharing(viewID, tenant, owner, map[string]any{
		"visibility": "restricted",
		"subjects":   []any{map[string]any{"type": "user", "id": "01HXUNKNOWNSUBJECT0000000000"}},
	})
	if unknown.status != http.StatusUnprocessableEntity || unknown.code() != "validation.invalid" {
		t.Fatalf("unknown subject = %d %s", unknown.status, unknown.code())
	}

	other := h.tenant()
	foreign := h.patchSharing(viewID, tenant, owner, map[string]any{
		"visibility": "restricted",
		"subjects":   []any{map[string]any{"type": "user", "id": other.UserID}},
	})
	if foreign.status != http.StatusUnprocessableEntity || foreign.code() != "validation.invalid" {
		t.Fatalf("foreign subject = %d %s", foreign.status, foreign.code())
	}
	// The two answers are the same: the endpoint is not an existence oracle.
	// The request id differs per request, so the comparison is the envelope.
	if unknown.code() != foreign.code() || errorMessage(unknown) != errorMessage(foreign) {
		t.Fatalf("unknown and foreign subjects must answer identically: unknown=%s foreign=%s", unknown.raw, foreign.raw)
	}
	if !sameDetails(unknown, foreign) {
		t.Fatalf("unknown and foreign subjects must answer identically: unknown=%s foreign=%s", unknown.raw, foreign.raw)
	}

	// A group subject covers its current members.
	group := h.group(tenant, "team-"+testIDs.New()[17:])
	member := h.user(tenant, "member")
	h.join(group, member, tenant)
	h.tableReader(tenant, owner, appID, tableID, member)
	shared := h.patchSharing(viewID, tenant, owner, map[string]any{
		"visibility": "restricted",
		"subjects":   []any{map[string]any{"type": "group", "id": group}},
	})
	if shared.status != http.StatusOK {
		t.Fatalf("group subject: %d %s", shared.status, shared.raw)
	}
	if res := h.getView(viewID, tenant, member); res.status != http.StatusOK {
		t.Fatalf("a group member must read the restricted view: %d %s", res.status, res.raw)
	}

	// A reader without view:manage cannot change the sharing.
	if res := h.patchSharing(viewID, tenant, member, map[string]any{"visibility": "public"}); res.status != http.StatusForbidden || res.code() != "perm.denied" {
		t.Fatalf("non-manager sharing update = %d %s", res.status, res.code())
	}
}

// TestPersonalViewStaysCreatorOnly pins D2.5: a personal view is invisible to
// everyone but its creator, even with a stored whitelist entry and a view-level
// binding.
func TestPersonalViewStaysCreatorOnly(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	appID, tableID := h.workTable(tnt)
	member := h.user(tenant, "member")
	res := h.createView(tableID, tenant, owner, map[string]any{
		"name": "我的", "type": "grid", "visibility": "personal",
	})
	if res.status != http.StatusCreated {
		t.Fatalf("create personal view: %d %s", res.status, res.raw)
	}
	viewID := lastID(t, res)

	// A stored whitelist entry (for example from a degraded configuration) and a
	// view-level grant do not change the personal rule.
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO view_subjects (view_id, subject_type, subject_id, created_at) VALUES ($1,$2,$3,$4)",
		viewID, "user", member, time.Now().UTC()); err != nil {
		t.Fatalf("store whitelist entry: %v", err)
	}
	h.viewRole(tenant, owner, appID, viewID, member, map[string][]string{"view": {"read"}})

	if got := h.getView(viewID, tenant, member); got.status != http.StatusNotFound {
		t.Fatalf("personal view of someone else = %d %s, want 404", got.status, got.raw)
	}
	if got := h.viewRecords(viewID, tenant, member, ""); got.status != http.StatusNotFound {
		t.Fatalf("personal records of someone else = %d %s, want 404", got.status, got.raw)
	}
	if got := h.listViews(tableID, tenant, member); containsView(got, viewID) {
		t.Fatalf("a personal view must not be listed for others: %s", got.raw)
	}
	if got := h.getView(viewID, tenant, owner); got.status != http.StatusOK {
		t.Fatalf("creator read: %d %s", got.status, got.raw)
	}
}

// TestViewBindingGrantsReadAndManageOnly pins D2.6: a view binding grants the
// view actions of its role on that view, manage implies read, a revocation takes
// effect on the next request, and the binding never grants records.
func TestViewBindingGrantsReadAndManageOnly(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	appID, tableID := h.workTable(tnt)
	member := h.user(tenant, "member")
	manager := h.user(tenant, "manager")
	stranger := h.user(tenant, "stranger")
	viewID := h.newShareView(t, tenant, owner, tableID, "绑定")

	_, bindingID := h.viewRole(tenant, owner, appID, viewID, member, map[string][]string{"view": {"read"}})
	if res := h.getView(viewID, tenant, member); res.status != http.StatusOK {
		t.Fatalf("view:read binding = %d %s", res.status, res.raw)
	}
	// The binding is view-only: it grants neither records nor other views.
	if res := h.viewRecords(viewID, tenant, member, ""); res.status != http.StatusForbidden || res.code() != "perm.denied" {
		t.Fatalf("a view binding must not grant records: %d %s", res.status, res.code())
	}
	if res := h.getView(viewID, tenant, stranger); res.status != http.StatusForbidden || res.code() != "perm.denied" {
		t.Fatalf("unbound read = %d %s, want 403 perm.denied", res.status, res.code())
	}

	// manage implies read.
	h.viewRole(tenant, owner, appID, viewID, manager, map[string][]string{"view": {"manage"}})
	if res := h.getView(viewID, tenant, manager); res.status != http.StatusOK {
		t.Fatalf("manage implies read: %d %s", res.status, res.raw)
	}
	if res := h.patchView(viewID, tenant, manager, map[string]any{"name": "改名"}); res.status != http.StatusOK {
		t.Fatalf("manage binding patch: %d %s", res.status, res.raw)
	}

	// Revoking the binding invalidates the cached grants of the next request.
	if res := h.unbind(appID, bindingID, tenant, owner); res.status != http.StatusNoContent {
		t.Fatalf("unbind: %d %s", res.status, res.raw)
	}
	if res := h.getView(viewID, tenant, member); res.status != http.StatusForbidden || res.code() != "perm.denied" {
		t.Fatalf("revoked binding = %d %s, want 403 perm.denied", res.status, res.code())
	}
}

// TestShareTokenLifecycle covers creation, the single plaintext response, the
// hash-only storage, revocation, expiry, anonymous access and tenant isolation.
func TestShareTokenLifecycle(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	appID, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "row-1"})
	member := h.user(tenant, "member")
	h.tableReader(tenant, owner, appID, tableID, member)
	viewID := h.newShareView(t, tenant, owner, tableID, "令牌")

	created := h.createToken(viewID, tenant, owner, map[string]any{})
	if created.status != http.StatusCreated {
		t.Fatalf("create token: %d %s", created.status, created.raw)
	}
	token, tokenID := shareTokenOf(t, created)
	if len(token) < 40 {
		t.Fatalf("token = %q, want 32 random bytes in base64url", token)
	}

	var stored string
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT token_hash FROM view_share_tokens WHERE id=$1", tokenID).Scan(&stored); err != nil {
		t.Fatalf("load token hash: %v", err)
	}
	if stored == token || len(stored) != 64 {
		t.Fatalf("stored token = %q, want the 64-char SHA-256 hash only", stored)
	}
	var leaked int
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM audit_logs WHERE action=$1 AND tenant_id=$2 AND after_summary::text LIKE $3",
		"view.share.token.create", tenant, "%"+token+"%").Scan(&leaked); err != nil {
		t.Fatalf("count audit leaks: %v", err)
	}
	if leaked != 0 {
		t.Fatalf("the plaintext token leaked into the audit trail")
	}

	if res := h.sharedRecords(token, tenant, member, ""); res.status != http.StatusOK {
		t.Fatalf("token read: %d %s", res.status, res.raw)
	}
	if res := h.sharedRecords(token, tenant, member, "?limit=1"); res.status != http.StatusOK {
		t.Fatalf("token read with pagination: %d %s", res.status, res.raw)
	}

	if res := h.revokeToken(viewID, tokenID, tenant, owner); res.status != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", res.status, res.raw)
	}
	if res := h.sharedRecords(token, tenant, member, ""); res.status != http.StatusForbidden || res.code() != "view.share_token_invalid" {
		t.Fatalf("revoked token = %d %s, want 403 view.share_token_invalid", res.status, res.code())
	}
	// Revocation is idempotent.
	if res := h.revokeToken(viewID, tokenID, tenant, owner); res.status != http.StatusNoContent {
		t.Fatalf("revoke twice: %d %s", res.status, res.raw)
	}

	// An expired token fails the same way.
	expiring := h.createToken(viewID, tenant, owner, map[string]any{})
	if expiring.status != http.StatusCreated {
		t.Fatalf("create expiring token: %d %s", expiring.status, expiring.raw)
	}
	expiredToken, expiredID := shareTokenOf(t, expiring)
	if _, err := h.Pool.Exec(context.Background(),
		"UPDATE view_share_tokens SET expires_at=now() - $2::interval WHERE id=$1", expiredID, "1 minute"); err != nil {
		t.Fatalf("expire token: %v", err)
	}
	if res := h.sharedRecords(expiredToken, tenant, member, ""); res.status != http.StatusForbidden || res.code() != "view.share_token_invalid" {
		t.Fatalf("expired token = %d %s, want 403 view.share_token_invalid", res.status, res.code())
	}

	// A past expiry is refused at creation time.
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	if res := h.createToken(viewID, tenant, owner, map[string]any{"expires_at": past}); res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("past expiry = %d %s", res.status, res.code())
	}

	// Unknown token, anonymous caller and another tenant all fail closed.
	if res := h.sharedRecords("not-a-real-token", tenant, member, ""); res.status != http.StatusForbidden || res.code() != "view.share_token_invalid" {
		t.Fatalf("unknown token = %d %s", res.status, res.code())
	}
	anonymous := h.get("/v1/shared/views/"+expiredToken+"/records", "", "")
	if anonymous.status != http.StatusUnauthorized {
		t.Fatalf("anonymous shared read = %d %s, want 401", anonymous.status, anonymous.raw)
	}
	foreign := h.tenant()
	if res := h.sharedRecords(token, foreign.TenantID, foreign.UserID, ""); res.status != http.StatusForbidden || res.code() != "view.share_token_invalid" {
		t.Fatalf("foreign token = %d %s", res.status, res.code())
	}
	// A token of another tenant is not even addressable for revocation.
	if res := h.revokeToken(viewID, tokenID, foreign.TenantID, foreign.UserID); res.status != http.StatusNotFound {
		t.Fatalf("foreign revocation = %d %s, want 404", res.status, res.raw)
	}
}

// TestShareTokenKeepsRecordAndFieldPermissions pins D2.7/D8.3: the token unlocks
// the view, never the records or the fields. The same caller gets the same page
// through the token and through the authenticated view endpoint.
func TestShareTokenKeepsRecordAndFieldPermissions(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	appID, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	note := h.addField(tenant, owner, tableID, data.FieldInput{Name: "note", Type: fieldtype.Text})
	h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "row-1", note.ID: "secret-1"})
	h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "row-2", note.ID: "secret-2"})
	viewID := h.newShareView(t, tenant, owner, tableID, "裁剪")
	created := h.createToken(viewID, tenant, owner, map[string]any{})
	if created.status != http.StatusCreated {
		t.Fatalf("create token: %d %s", created.status, created.raw)
	}
	token, _ := shareTokenOf(t, created)

	// view:read alone is not enough: the record pipeline still needs record:read.
	viewer := h.user(tenant, "viewer")
	h.viewRole(tenant, owner, appID, viewID, viewer, map[string][]string{"view": {"read"}})
	if res := h.sharedRecords(token, tenant, viewer, ""); res.status != http.StatusForbidden || res.code() != "perm.denied" {
		t.Fatalf("token without record:read = %d %s, want 403 perm.denied", res.status, res.code())
	}

	// A scoped reader keeps its row predicate and its field denial.
	scoped := h.user(tenant, "scoped")
	h.scopedRole(tenant, owner, appID, tableID, scoped, map[string][]string{
		"table": {"read"}, "view": {"read"}, "record": {"read"},
	}, map[string]any{"field": primary.ID, "op": "eq", "value": "row-1"},
		map[string]any{note.ID: map[string]any{"read": false}})

	viaToken := h.sharedRecords(token, tenant, scoped, "")
	if viaToken.status != http.StatusOK {
		t.Fatalf("scoped token read: %d %s", viaToken.status, viaToken.raw)
	}
	items := viaToken.items()
	if len(items) != 1 {
		t.Fatalf("row predicate rows = %d, want 1: %s", len(items), viaToken.raw)
	}
	record, _ := items[0].(map[string]any)
	if _, present := dataOf(record)[note.ID]; present {
		t.Fatalf("a field the caller cannot read leaked through the token: %v", dataOf(record))
	}
	if direct := h.viewRecords(viewID, tenant, scoped, ""); len(direct.items()) != len(items) {
		t.Fatalf("token and direct pages differ: %d vs %d", len(items), len(direct.items()))
	}
}

// TestSharingWritesAuditAndRequiresManage covers the audit trail of the sharing
// surface and the management permission it requires.
func TestSharingWritesAuditAndRequiresManage(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	appID, tableID := h.workTable(tnt)
	member := h.user(tenant, "member")
	h.tableReader(tenant, owner, appID, tableID, member)
	viewID := h.newShareView(t, tenant, owner, tableID, "审计")

	if res := h.patchSharing(viewID, tenant, member, map[string]any{"visibility": "public"}); res.status != http.StatusForbidden || res.code() != "perm.denied" {
		t.Fatalf("reader sharing update = %d %s", res.status, res.code())
	}
	if res := h.patchSharing(viewID, tenant, owner, map[string]any{
		"visibility": "restricted",
		"subjects":   []any{map[string]any{"type": "user", "id": member}},
	}); res.status != http.StatusOK {
		t.Fatalf("owner sharing update: %d %s", res.status, res.raw)
	}
	if got := h.auditCount(tenant, "view.share.update"); got != 1 {
		t.Fatalf("view.share.update audit rows = %d, want 1", got)
	}

	created := h.createToken(viewID, tenant, owner, map[string]any{})
	if created.status != http.StatusCreated {
		t.Fatalf("create token: %d %s", created.status, created.raw)
	}
	_, tokenID := shareTokenOf(t, created)
	if got := h.auditCount(tenant, "view.share.token.create"); got != 1 {
		t.Fatalf("view.share.token.create audit rows = %d, want 1", got)
	}
	if res := h.revokeToken(viewID, tokenID, tenant, owner); res.status != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", res.status, res.raw)
	}
	if got := h.auditCount(tenant, "view.share.token.revoke"); got != 1 {
		t.Fatalf("view.share.token.revoke audit rows = %d, want 1", got)
	}
}
