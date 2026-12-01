package views_test

import (
	"context"
	"net/http"
	"testing"
)

// shareView stores the visibility and the whitelist of one view.
func (h *harness) shareView(viewID, tenant, user, visibility string, subjects ...map[string]any) apiResponse {
	h.t.Helper()
	if subjects == nil {
		subjects = []map[string]any{}
	}
	return h.do(request{method: http.MethodPatch, path: "/v1/views/" + viewID + "/sharing",
		body: map[string]any{"visibility": visibility, "subjects": subjects}, tenant: tenant, user: user})
}

// TestDeletedWhitelistSubjectDegradesToCreatorOnly pins the cross-channel
// degradation of spec D2.9: a restricted view whose whitelisted group was
// deleted keeps serving its creator and says so in the read warnings, while the
// members that only reached it through the deleted group lose it. The view
// never becomes public because its audience disappeared.
func TestDeletedWhitelistSubjectDegradesToCreatorOnly(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	appID, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "a"})

	member := h.user(tenant, "whitelisted")
	h.scopedRole(tenant, owner, appID, tableID, member, map[string][]string{
		"table":  {"read"},
		"record": {"read"},
		"view":   {"read"},
	}, nil, nil)
	group := h.group(tenant, "设计组")
	h.join(group, member, tenant)

	created := h.createView(tableID, tenant, owner, map[string]any{"name": "敏感看板", "type": "grid"})
	if created.status != http.StatusCreated {
		t.Fatalf("create view: %d %s", created.status, created.raw)
	}
	viewID := lastID(t, created)
	if shared := h.shareView(viewID, tenant, owner, "restricted",
		map[string]any{"type": "group", "id": group}); shared.status != http.StatusOK {
		t.Fatalf("share view: %d %s", shared.status, shared.raw)
	}
	// Before the subject disappears the group member reads the view.
	if res := h.viewRecords(viewID, tenant, member, ""); res.status != http.StatusOK {
		t.Fatalf("member read before the deletion = %d %s", res.status, res.raw)
	}

	if _, err := h.Pool.Exec(context.Background(), "DELETE FROM groups WHERE id=$1", group); err != nil {
		t.Fatalf("delete group: %v", err)
	}

	// The creator keeps the view and the read reports the entry to repair.
	degraded := h.viewRecords(viewID, tenant, owner, "")
	if degraded.status != http.StatusOK {
		t.Fatalf("creator read after the deletion = %d %s", degraded.status, degraded.raw)
	}
	warnings := degraded.warnings()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one for the deleted whitelist entry", warnings)
	}
	warning, _ := warnings[0].(map[string]any)
	if warning["field"] != group || warning["code"] != "view.subject_deleted" {
		t.Fatalf("warning = %v", warning)
	}
	if message, _ := warning["message"].(string); message == "" {
		t.Fatalf("the warning must explain the degradation")
	}

	// The member only reached the view through the deleted group.
	if res := h.viewRecords(viewID, tenant, member, ""); res.status != http.StatusForbidden || res.code() != "view.forbidden" {
		t.Fatalf("member read after the deletion = %d %s, want 403 view.forbidden", res.status, res.raw)
	}
	// The view did not become public by losing its audience.
	if res := h.getView(viewID, tenant, member); res.status != http.StatusForbidden {
		t.Fatalf("member snapshot after the deletion = %d %s, want 403", res.status, res.raw)
	}
}
