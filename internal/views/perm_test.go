package views_test

import (
	"net/http"
	"testing"
)

// TestGroupedViewRespectsFieldPermissions pins the permission anchor of the
// grouped read: a group dimension the caller may not read is the same 403 as a
// sort key (the summary must not become a value oracle), and a column the view
// hides stays out of the payload while the summary still counts its rows.
func TestGroupedViewRespectsFieldPermissions(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	editor := h.user(tenant, "editor")
	appID, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	f := newGroupFixture(h, tenant, owner, tableID)
	f.seed(h, tenant, owner, tableID, primary.ID)
	h.scopedRole(tenant, owner, appID, tableID, editor, map[string][]string{
		"table":  {"read"},
		"view":   {"read"},
		"record": {"read"},
	}, nil, map[string]any{f.stage: map[string]any{"read": false}})

	grouped := h.createView(tableID, tenant, owner, map[string]any{
		"name": "按阶段", "type": "grid",
		"config": map[string]any{"group": []any{f.stage}},
	})
	if grouped.status != http.StatusCreated {
		t.Fatalf("create grouped view: %d %s", grouped.status, grouped.raw)
	}
	forbidden := h.viewRecords(lastID(t, grouped), tenant, editor, "")
	if forbidden.status != http.StatusForbidden || forbidden.code() != "field.forbidden" {
		t.Fatalf("unreadable group dimension = %d %s, want 403 field.forbidden", forbidden.status, forbidden.code())
	}

	// A visible group dimension over a column the view hides: the payload loses
	// the column, the summary keeps its counts, and the omitted column is not
	// reported as a permission omission.
	hidden := h.createView(tableID, tenant, owner, map[string]any{
		"name": "隐藏阶段列", "type": "grid",
		"config": map[string]any{
			"group":  []any{f.stage},
			"fields": []any{map[string]any{"field": f.stage, "hidden": true}},
		},
	})
	if hidden.status != http.StatusCreated {
		t.Fatalf("create hidden grouped view: %d %s", hidden.status, hidden.raw)
	}
	page := h.viewRecords(lastID(t, hidden), tenant, owner, "")
	if page.status != http.StatusOK {
		t.Fatalf("hidden grouped read: %d %s", page.status, page.raw)
	}
	for _, item := range page.items() {
		record, _ := item.(map[string]any)
		if _, present := dataOf(record)[f.stage]; present {
			t.Fatalf("a hidden group column leaked into the payload: %v", dataOf(record))
		}
		if omitted := stringsOf(record["fields_omitted"]); len(omitted) != 0 {
			t.Fatalf("a hidden column is view configuration, not a permission omission: %v", omitted)
		}
	}
	counts := groupCounts(t, page)
	if len(counts) != 2 || counts[canonicalJSON(t, "opt-a")] != 2 || counts[canonicalJSON(t, "opt-b")] != 1 {
		t.Fatalf("hidden group counts = %v", counts)
	}
}
