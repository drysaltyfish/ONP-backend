package views_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// TestViewFilterCannotWidenTheRowPredicate pins the security rule of a view
// read: the stored filter is ANDed with the row predicate, so no view
// configuration can reach a row outside the caller's scope.
func TestViewFilterCannotWidenTheRowPredicate(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	editor := h.user(tenant, "editor")
	appID, tableID := h.newApp(tenant, owner, "Alpha")
	primary := h.primaryField(tenant, owner, tableID)
	assignee := h.addField(tenant, owner, tableID, data.FieldInput{Name: "assignee", Type: fieldtype.Text})
	mine := h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "mine", assignee.ID: "editor"})
	theirs := h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "theirs", assignee.ID: "someone"})
	h.scopedRole(tenant, owner, appID, tableID, editor, map[string][]string{
		"table":  {"read"},
		"view":   {"read"},
		"record": {"read"},
	}, map[string]any{"field": assignee.ID, "op": "eq", "value": "editor"}, nil)

	open := h.createView(tableID, tenant, owner, map[string]any{
		"name": "全部", "type": "grid",
		"config": map[string]any{"filter": map[string]any{"field": primary.ID, "op": "is_not_empty"}},
	})
	if open.status != http.StatusCreated {
		t.Fatalf("create open view: %d %s", open.status, open.raw)
	}
	page := h.viewRecords(lastID(t, open), tenant, editor, "")
	if got := recordIDs(page); len(got) != 1 || got[0] != mine["id"] {
		t.Fatalf("view rows outside the predicate = %v, want [%v]", got, mine["id"])
	}

	// A filter that only matches a row outside the predicate returns no row:
	// the view narrows, it never widens.
	outside := h.createView(tableID, tenant, owner, map[string]any{
		"name": "他人", "type": "grid",
		"config": map[string]any{"filter": map[string]any{"field": assignee.ID, "op": "eq", "value": "someone"}},
	})
	if outside.status != http.StatusCreated {
		t.Fatalf("create outside view: %d %s", outside.status, outside.raw)
	}
	page = h.viewRecords(lastID(t, outside), tenant, editor, "")
	if page.status != http.StatusOK || len(page.items()) != 0 {
		t.Fatalf("rows outside the predicate leaked: %d %v", page.status, recordIDs(page))
	}
	_ = theirs
}

// TestViewFilterOnUnreadableFieldIsForbidden checks that a stored filter which
// names a field the caller may not read is refused instead of being used to
// infer the field's values.
func TestViewFilterOnUnreadableFieldIsForbidden(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	editor := h.user(tenant, "editor")
	appID, tableID := h.newApp(tenant, owner, "Alpha")
	primary := h.primaryField(tenant, owner, tableID)
	secret := h.addField(tenant, owner, tableID, data.FieldInput{Name: "secret", Type: fieldtype.Text})
	h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "row", secret.ID: "concealed"})
	h.scopedRole(tenant, owner, appID, tableID, editor, map[string][]string{
		"table":  {"read"},
		"view":   {"read"},
		"record": {"read"},
	}, nil, map[string]any{secret.ID: map[string]any{"read": false}})

	view := h.createView(tableID, tenant, owner, map[string]any{
		"name": "机密", "type": "grid",
		"config": map[string]any{"filter": map[string]any{"field": secret.ID, "op": "eq", "value": "concealed"}},
	})
	if view.status != http.StatusCreated {
		t.Fatalf("the owner may save a view over a field it can read: %d %s", view.status, view.raw)
	}
	res := h.viewRecords(lastID(t, view), tenant, editor, "")
	if res.status != http.StatusForbidden || res.code() != "field.forbidden" {
		t.Fatalf("unreadable filter field = %d %s, want 403 field.forbidden", res.status, res.code())
	}

	// A sort key on the same field is refused the same way.
	sorted := h.createView(tableID, tenant, owner, map[string]any{
		"name": "排序", "type": "grid",
		"config": map[string]any{"sort": []any{map[string]any{"field": secret.ID, "direction": "asc"}}},
	})
	if sorted.status != http.StatusCreated {
		t.Fatalf("create sorted view: %d %s", sorted.status, sorted.raw)
	}
	res = h.viewRecords(lastID(t, sorted), tenant, editor, "")
	if res.status != http.StatusForbidden || res.code() != "field.forbidden" {
		t.Fatalf("unreadable sort field = %d %s, want 403 field.forbidden", res.status, res.code())
	}
}

// TestDeletedFieldDegradesWithWarnings checks the graceful degradation of a
// stored configuration whose field was deleted: the read succeeds, the field is
// ignored everywhere and a warning names it, while saving a configuration that
// references a field outside the table stays a 422.
func TestDeletedFieldDegradesWithWarnings(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	primary := h.primaryField(tenant, owner, tableID)
	victim := h.addField(tenant, owner, tableID, data.FieldInput{Name: "victim", Type: fieldtype.Text})
	h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "row", victim.ID: "value"})

	view := h.createView(tableID, tenant, owner, map[string]any{
		"name": "降级", "type": "grid",
		"config": map[string]any{
			"filter": map[string]any{"field": victim.ID, "op": "is_not_empty"},
			"sort":   []any{map[string]any{"field": victim.ID, "direction": "asc"}},
			"fields": []any{
				map[string]any{"field": primary.ID},
				map[string]any{"field": victim.ID, "width": 180},
			},
		},
	})
	if view.status != http.StatusCreated {
		t.Fatalf("create view: %d %s", view.status, view.raw)
	}
	viewID := lastID(t, view)
	if err := h.data.DeleteField(h.ctx(tenant, owner), tableID, victim.ID); err != nil {
		t.Fatalf("delete field: %v", err)
	}

	res := h.viewRecords(viewID, tenant, owner, "")
	if res.status != http.StatusOK {
		t.Fatalf("a deleted field must not break the read: %d %s", res.status, res.raw)
	}
	if len(res.items()) != 1 {
		t.Fatalf("rows = %d, want the surviving row", len(res.items()))
	}
	warnings := res.warnings()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one for the deleted field", warnings)
	}
	warning, _ := warnings[0].(map[string]any)
	if warning["field"] != victim.ID || warning["code"] != "view.field_deleted" {
		t.Fatalf("warning = %v", warning)
	}
	if _, present := dataOf(res.item(0))[victim.ID]; present {
		t.Fatalf("the deleted field reached the payload: %v", dataOf(res.item(0)))
	}

	// Saving a configuration that names a field outside the table is refused.
	unknown := testIDs.New()
	saved := h.patchView(viewID, tenant, owner, map[string]any{
		"config": map[string]any{
			"fields": []any{map[string]any{"field": unknown}},
		},
	})
	if saved.status != http.StatusUnprocessableEntity {
		t.Fatalf("save over an unknown field = %d %s, want 422", saved.status, saved.raw)
	}
	created := h.createView(tableID, tenant, owner, map[string]any{
		"name": "未知字段", "type": "grid",
		"config": map[string]any{
			"sort": []any{map[string]any{"field": unknown, "direction": "asc"}},
		},
	})
	if created.status != http.StatusUnprocessableEntity {
		t.Fatalf("create over an unknown sort field = %d %s, want 422", created.status, created.raw)
	}
}

// TestViewRecordsPagination checks that the view read exposes both pagination
// modes of the query pipeline.
func TestViewRecordsPagination(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	primary := h.primaryField(tenant, owner, tableID)
	for _, value := range []string{"a", "b", "c"} {
		h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: value})
	}
	viewID := h.listViews(tableID, tenant, owner).item(0)["id"].(string)

	first := h.viewRecords(viewID, tenant, owner, "limit=2")
	if first.status != http.StatusOK || len(first.items()) != 2 {
		t.Fatalf("first page: %d %s", first.status, first.raw)
	}
	if total, _ := first.body["total"].(float64); total != 3 {
		t.Fatalf("offset mode total = %v, want 3", first.body["total"])
	}
	cursor, _ := first.body["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("next_cursor missing: %s", first.raw)
	}
	second := h.viewRecords(viewID, tenant, owner, "limit=2&cursor="+cursor)
	if second.status != http.StatusOK || len(second.items()) != 1 {
		t.Fatalf("cursor page: %d %s", second.status, second.raw)
	}
	if _, present := second.body["total"]; present {
		t.Fatalf("cursor mode must not report a total: %s", second.raw)
	}
	// The page cap still applies to a view read.
	if over := h.viewRecords(viewID, tenant, owner, "limit=1001"); over.status != http.StatusUnprocessableEntity {
		t.Fatalf("page size cap = %d %s, want 422", over.status, over.raw)
	}
}
