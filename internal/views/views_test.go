package views_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

func fieldIDs(fields []data.Field) []string {
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		out = append(out, field.ID)
	}
	return out
}

func lastID(t *testing.T, res apiResponse) string {
	t.Helper()
	view, _ := res.body["id"].(string)
	if view == "" {
		t.Fatalf("response has no view id: %s", res.raw)
	}
	return view
}

// TestDefaultViewIsCreatedWithEveryTable covers the default grid view the
// table-creation transaction installs: the application default table and an
// explicit table both get one, every field is listed in table order, the row
// height is short and the view is immediately readable.
func TestDefaultViewIsCreatedWithEveryTable(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	appID, tableID := h.newApp(tenant, owner, "Alpha")

	res := h.listViews(tableID, tenant, owner)
	if res.status != http.StatusOK {
		t.Fatalf("list views: %d %s", res.status, res.raw)
	}
	if len(res.items()) != 1 {
		t.Fatalf("views = %d, want the default view", len(res.items()))
	}
	view := res.item(0)
	if view["name"] != "表格" || view["type"] != "grid" || view["visibility"] != "public" {
		t.Fatalf("default view = %v", view)
	}
	fields := h.fields(tenant, owner, tableID)
	if got := entryFields(view); !equalStrings(got, fieldIDs(fields)) {
		t.Fatalf("default view fields = %v, want %v", got, fieldIDs(fields))
	}
	for _, entry := range fieldEntries(view) {
		if hidden, _ := entry["hidden"].(bool); hidden {
			t.Fatalf("default view hides %v", entry["field"])
		}
	}
	if height, _ := configOf(view)["row_height"].(string); height != "short" {
		t.Fatalf("row height = %v, want short", configOf(view)["row_height"])
	}
	defaultID, _ := view["id"].(string)
	if page := h.viewRecords(defaultID, tenant, owner, ""); page.status != http.StatusOK {
		t.Fatalf("the default view is immediately readable: %d %s", page.status, page.raw)
	}

	// An explicit table (with its own initial field) also gets a default view
	// inside the same transaction.
	table, err := h.data.CreateTable(h.ctx(tenant, owner), appID, data.TableInput{
		Name:   "Tasks",
		Fields: []data.FieldInput{{Name: "amount", Type: fieldtype.Number}},
	})
	if err != nil {
		t.Fatalf("create table: %v", err)
	}
	explicit := h.listViews(table.ID, tenant, owner)
	if explicit.status != http.StatusOK || len(explicit.items()) != 1 {
		t.Fatalf("explicit table views = %d %s", len(explicit.items()), explicit.raw)
	}
	want := fieldIDs(h.fields(tenant, owner, table.ID))
	if got := entryFields(explicit.item(0)); !equalStrings(got, want) {
		t.Fatalf("explicit table default fields = %v, want %v", got, want)
	}
}

// TestUnsupportedViewShapesAreRejected pins the 422 semantics of M1: only grid
// views with public or personal visibility are accepted, and an unsupported
// configuration section is refused instead of being stored silently.
func TestUnsupportedViewShapesAreRejected(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")

	cases := []struct {
		name string
		body map[string]any
		code string
	}{
		{"kanban", map[string]any{"name": "看板", "type": "kanban"}, "validation.view_type_unsupported"},
		{"calendar", map[string]any{"name": "日历", "type": "calendar"}, "validation.view_type_unsupported"},
		{"gantt", map[string]any{"name": "甘特", "type": "gantt"}, "validation.view_type_unsupported"},
		{"form", map[string]any{"name": "表单", "type": "form"}, "validation.view_type_unsupported"},
		{"restricted", map[string]any{"name": "受限", "type": "grid", "visibility": "restricted"}, "validation.view_visibility_unsupported"},
		{"group", map[string]any{"name": "分组", "type": "grid", "config": map[string]any{"group": []any{"a"}}}, "validation.view_config_unsupported"},
		{"form-config", map[string]any{"name": "表单配置", "type": "grid", "config": map[string]any{"form": map[string]any{"enabled": true}}}, "validation.view_config_unsupported"},
	}
	for _, c := range cases {
		res := h.createView(tableID, tenant, owner, c.body)
		if res.status != http.StatusUnprocessableEntity || res.code() != c.code {
			t.Fatalf("%s: %d %s, want 422 %s", c.name, res.status, res.code(), c.code)
		}
	}
	if items := h.listViews(tableID, tenant, owner).items(); len(items) != 1 {
		t.Fatalf("a rejected view must not be stored: %d views", len(items))
	}

	// The form and sharing endpoints are not mounted in M1.
	viewID := h.listViews(tableID, tenant, owner).item(0)["id"].(string)
	if res := h.get("/v1/views/"+viewID+"/form", tenant, owner); res.status != http.StatusNotFound {
		t.Fatalf("GET form = %d, want 404", res.status)
	}
	res := h.do(request{method: http.MethodPatch, path: "/v1/views/" + viewID + "/sharing",
		body: map[string]any{"visibility": "public"}, tenant: tenant, user: owner})
	if res.status != http.StatusNotFound {
		t.Fatalf("PATCH sharing = %d, want 404", res.status)
	}
}

// TestTwoViewsKeepIndependentFilters is the core F-VEW acceptance case: two
// views of one table filter the same rows differently and editing one leaves
// the other untouched.
func TestTwoViewsKeepIndependentFilters(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	primary := h.primaryField(tenant, owner, tableID)
	alpha := h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "alpha"})
	beta := h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "beta"})

	alphaOnly := h.createView(tableID, tenant, owner, map[string]any{
		"name": "Alpha", "type": "grid",
		"config": map[string]any{"filter": map[string]any{"field": primary.ID, "op": "eq", "value": "alpha"}},
	})
	if alphaOnly.status != http.StatusCreated {
		t.Fatalf("create alpha view: %d %s", alphaOnly.status, alphaOnly.raw)
	}
	betaOnly := h.createView(tableID, tenant, owner, map[string]any{
		"name": "Beta", "type": "grid",
		"config": map[string]any{"filter": map[string]any{"field": primary.ID, "op": "eq", "value": "beta"}},
	})
	if betaOnly.status != http.StatusCreated {
		t.Fatalf("create beta view: %d %s", betaOnly.status, betaOnly.raw)
	}
	alphaView, betaView := lastID(t, alphaOnly), lastID(t, betaOnly)

	page := h.viewRecords(alphaView, tenant, owner, "")
	if got := recordIDs(page); len(got) != 1 || got[0] != alpha["id"] {
		t.Fatalf("alpha view rows = %v, want [%v]", got, alpha["id"])
	}
	page = h.viewRecords(betaView, tenant, owner, "")
	if got := recordIDs(page); len(got) != 1 || got[0] != beta["id"] {
		t.Fatalf("beta view rows = %v, want [%v]", got, beta["id"])
	}

	// Editing one view's filter does not move the other one.
	res := h.patchView(alphaView, tenant, owner, map[string]any{
		"config": map[string]any{"filter": map[string]any{"field": primary.ID, "op": "eq", "value": "beta"}},
	})
	if res.status != http.StatusOK {
		t.Fatalf("patch alpha view: %d %s", res.status, res.raw)
	}
	page = h.viewRecords(alphaView, tenant, owner, "")
	if got := recordIDs(page); len(got) != 1 || got[0] != beta["id"] {
		t.Fatalf("patched alpha rows = %v, want [%v]", got, beta["id"])
	}
	page = h.viewRecords(betaView, tenant, owner, "")
	if got := recordIDs(page); len(got) != 1 || got[0] != beta["id"] {
		t.Fatalf("beta view changed with alpha: %v", got)
	}
}

// TestViewFieldVisibilityAndWidths checks that hidden fields never reach the
// record payload, are not reported as permission omissions, and that column
// widths and the row height round-trip through PATCH.
func TestViewFieldVisibilityAndWidths(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	primary := h.primaryField(tenant, owner, tableID)
	secret := h.addField(tenant, owner, tableID, data.FieldInput{Name: "secret", Type: fieldtype.Text})
	h.createRecord(tableID, tenant, owner, map[string]any{primary.ID: "row", secret.ID: "concealed"})

	viewID := h.listViews(tableID, tenant, owner).item(0)["id"].(string)
	res := h.patchView(viewID, tenant, owner, map[string]any{
		"config": map[string]any{
			"row_height": "tall",
			"fields": []any{
				map[string]any{"field": primary.ID, "width": 240},
				map[string]any{"field": secret.ID, "hidden": true},
			},
		},
	})
	if res.status != http.StatusOK {
		t.Fatalf("patch view config: %d %s", res.status, res.raw)
	}
	stored := h.getView(viewID, tenant, owner)
	if stored.status != http.StatusOK {
		t.Fatalf("get view: %d %s", stored.status, stored.raw)
	}
	if height, _ := configOf(stored.body)["row_height"].(string); height != "tall" {
		t.Fatalf("row height = %v, want tall", configOf(stored.body)["row_height"])
	}
	entries := fieldEntries(stored.body)
	if len(entries) != 2 {
		t.Fatalf("field entries = %v", entries)
	}
	if width, _ := entries[0]["width"].(float64); width != 240 {
		t.Fatalf("width = %v, want 240", entries[0]["width"])
	}
	if hidden, _ := entries[1]["hidden"].(bool); !hidden {
		t.Fatalf("hidden flag = %v, want true", entries[1]["hidden"])
	}

	page := h.viewRecords(viewID, tenant, owner, "")
	if page.status != http.StatusOK || len(page.items()) != 1 {
		t.Fatalf("view records: %d %s", page.status, page.raw)
	}
	record := page.item(0)
	if _, present := dataOf(record)[secret.ID]; present {
		t.Fatalf("a hidden field leaked into the payload: %v", dataOf(record))
	}
	if omitted := stringsOf(record["fields_omitted"]); len(omitted) != 0 {
		t.Fatalf("a hidden field is view configuration, not a permission omission: %v", omitted)
	}
	if dataOf(record)[primary.ID] != "row" {
		t.Fatalf("visible field missing: %v", dataOf(record))
	}
}

// TestPatchReplacesOnlyPresentSections pins the PATCH section semantics: a
// present configuration section replaces the stored one, an absent section is
// untouched and the name is independent.
func TestPatchReplacesOnlyPresentSections(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	primary := h.primaryField(tenant, owner, tableID)
	viewID := h.listViews(tableID, tenant, owner).item(0)["id"].(string)

	res := h.patchView(viewID, tenant, owner, map[string]any{
		"config": map[string]any{
			"filter":     map[string]any{"field": primary.ID, "op": "is_not_empty"},
			"row_height": "medium",
		},
	})
	if res.status != http.StatusOK {
		t.Fatalf("seed view config: %d %s", res.status, res.raw)
	}
	res = h.patchView(viewID, tenant, owner, map[string]any{
		"name": "重命名",
		"config": map[string]any{"sort": []any{
			map[string]any{"field": primary.ID, "direction": "desc"},
		}},
	})
	if res.status != http.StatusOK {
		t.Fatalf("patch sort only: %d %s", res.status, res.raw)
	}
	if res.body["name"] != "重命名" {
		t.Fatalf("name = %v", res.body["name"])
	}
	config := configOf(res.body)
	if filter, ok := config["filter"].(map[string]any); !ok || filter["op"] != "is_not_empty" {
		t.Fatalf("an absent filter section was cleared: %v", config["filter"])
	}
	if height, _ := config["row_height"].(string); height != "medium" {
		t.Fatalf("an absent row_height section was cleared: %v", config["row_height"])
	}
	sortKeys, _ := config["sort"].([]any)
	if len(sortKeys) != 1 {
		t.Fatalf("sort = %v", config["sort"])
	}
	// An explicit empty filter clears the stored one.
	res = h.patchView(viewID, tenant, owner, map[string]any{"config": map[string]any{"filter": nil}})
	if res.status != http.StatusOK {
		t.Fatalf("clear filter: %d %s", res.status, res.raw)
	}
	if _, present := configOf(res.body)["filter"]; present {
		t.Fatalf("explicit null must clear the filter: %v", configOf(res.body)["filter"])
	}
}

// TestPersonalViewIsOnlyVisibleToItsCreator checks the personal visibility
// rule: the creator lists and reads it, another member neither sees it in the
// list nor reaches it directly.
func TestPersonalViewIsOnlyVisibleToItsCreator(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	editor := h.user(tenant, "editor")
	appID, tableID := h.newApp(tenant, owner, "Alpha")
	h.scopedRole(tenant, owner, appID, tableID, editor, map[string][]string{
		"table":  {"read"},
		"view":   {"read", "manage"},
		"record": {"read"},
	}, nil, nil)

	res := h.createView(tableID, tenant, owner, map[string]any{"name": "我的视图", "type": "grid", "visibility": "personal"})
	if res.status != http.StatusCreated {
		t.Fatalf("create personal view: %d %s", res.status, res.raw)
	}
	viewID := lastID(t, res)
	if items := h.listViews(tableID, tenant, owner).items(); len(items) != 2 {
		t.Fatalf("creator views = %d, want 2", len(items))
	}
	other := h.listViews(tableID, tenant, editor)
	if items := other.items(); len(items) != 1 || other.item(0)["visibility"] != "public" {
		t.Fatalf("a personal view leaked into another member's list: %v", items)
	}
	if got := h.getView(viewID, tenant, editor); got.status != http.StatusNotFound {
		t.Fatalf("direct personal view read = %d, want 404", got.status)
	}
	if got := h.viewRecords(viewID, tenant, editor, ""); got.status != http.StatusNotFound {
		t.Fatalf("personal view records = %d, want 404", got.status)
	}
	if got := h.viewRecords(viewID, tenant, owner, ""); got.status != http.StatusOK {
		t.Fatalf("creator records = %d %s", got.status, got.raw)
	}
}

// TestDeleteKeepsAtLeastOneView covers soft deletion and the last-view guard.
func TestDeleteKeepsAtLeastOneView(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	res := h.createView(tableID, tenant, owner, map[string]any{"name": "second", "type": "grid"})
	if res.status != http.StatusCreated {
		t.Fatalf("create view: %d %s", res.status, res.raw)
	}
	extra := lastID(t, res)

	if got := h.deleteView(extra, tenant, owner); got.status != http.StatusNoContent {
		t.Fatalf("delete non-last view = %d %s", got.status, got.raw)
	}
	if items := h.listViews(tableID, tenant, owner).items(); len(items) != 1 {
		t.Fatalf("views after delete = %d, want 1", len(items))
	}
	if got := h.getView(extra, tenant, owner); got.status != http.StatusNotFound {
		t.Fatalf("a soft deleted view is gone: %d", got.status)
	}

	last := h.listViews(tableID, tenant, owner).item(0)["id"].(string)
	got := h.deleteView(last, tenant, owner)
	if got.status != http.StatusConflict || got.code() != "view.last_view" {
		t.Fatalf("delete last view = %d %s, want 409 view.last_view", got.status, got.code())
	}
}

// TestDuplicateCreatesAnIndependentCopy checks the copy semantics: a new name
// with the copy suffix, an independent configuration and an unchanged source.
func TestDuplicateCreatesAnIndependentCopy(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	primary := h.primaryField(tenant, owner, tableID)

	res := h.createView(tableID, tenant, owner, map[string]any{
		"name": "源视图", "type": "grid",
		"config": map[string]any{"filter": map[string]any{"field": primary.ID, "op": "is_not_empty"}},
	})
	if res.status != http.StatusCreated {
		t.Fatalf("create view: %d %s", res.status, res.raw)
	}
	source := lastID(t, res)

	first := h.duplicateView(source, tenant, owner)
	if first.status != http.StatusCreated {
		t.Fatalf("duplicate: %d %s", first.status, first.raw)
	}
	if name, _ := first.body["name"].(string); name != "源视图 副本" {
		t.Fatalf("copy name = %v", first.body["name"])
	}
	if _, ok := configOf(first.body)["filter"].(map[string]any); !ok {
		t.Fatalf("copy lost the source configuration: %v", configOf(first.body))
	}
	copyID := lastID(t, first)

	second := h.duplicateView(source, tenant, owner)
	if second.status != http.StatusCreated {
		t.Fatalf("second duplicate: %d %s", second.status, second.raw)
	}
	if name, _ := second.body["name"].(string); name == "源视图 副本" {
		t.Fatalf("copy names must stay unique, got %q twice", name)
	}

	// Editing the copy leaves the source untouched.
	patched := h.patchView(copyID, tenant, owner, map[string]any{
		"config": map[string]any{"filter": map[string]any{"field": primary.ID, "op": "is_empty"}},
	})
	if patched.status != http.StatusOK {
		t.Fatalf("patch copy: %d %s", patched.status, patched.raw)
	}
	sourceView := h.getView(source, tenant, owner)
	filter, _ := configOf(sourceView.body)["filter"].(map[string]any)
	if filter["op"] != "is_not_empty" {
		t.Fatalf("the copy and the source share configuration: %v", filter)
	}
}

// TestViewVersionConflict covers the optional optimistic lock: a stale version
// is refused, a matching or absent one applies and bumps the version, and every
// successful update is audited.
func TestViewVersionConflict(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	viewID := h.listViews(tableID, tenant, owner).item(0)["id"].(string)

	started := h.getView(viewID, tenant, owner)
	if version, _ := started.body["version"].(float64); version != 1 {
		t.Fatalf("initial version = %v, want 1", started.body["version"])
	}
	res := h.patchView(viewID, tenant, owner, map[string]any{"name": "第一次"})
	if res.status != http.StatusOK {
		t.Fatalf("patch without version: %d %s", res.status, res.raw)
	}
	if version, _ := res.body["version"].(float64); version != 2 {
		t.Fatalf("version after patch = %v, want 2", res.body["version"])
	}

	stale := h.patchView(viewID, tenant, owner, map[string]any{"name": "过期写入", "version": 1})
	if stale.status != http.StatusConflict || stale.code() != "view.version_conflict" {
		t.Fatalf("stale patch = %d %s, want 409 view.version_conflict", stale.status, stale.code())
	}
	current := h.patchView(viewID, tenant, owner, map[string]any{"name": "第二次", "version": 2})
	if current.status != http.StatusOK {
		t.Fatalf("patch with current version: %d %s", current.status, current.raw)
	}
	if version, _ := current.body["version"].(float64); version != 3 {
		t.Fatalf("version = %v, want 3", current.body["version"])
	}
	if rows := h.auditCount(tenant, "view.update"); rows != 2 {
		t.Fatalf("view.update audit rows = %d, want 2", rows)
	}
}

// TestCrossTenantViewsAndLimit covers tenant isolation and the view count
// limit.
func TestCrossTenantViewsAndLimit(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	other := h.tenant("globex")
	owner := h.user(tenant, "owner")
	stranger := h.user(other, "stranger")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	viewID := h.listViews(tableID, tenant, owner).item(0)["id"].(string)

	if got := h.getView(viewID, other, stranger); got.status != http.StatusNotFound {
		t.Fatalf("cross tenant view read = %d, want 404", got.status)
	}
	if got := h.patchView(viewID, other, stranger, map[string]any{"name": "hijack"}); got.status != http.StatusNotFound {
		t.Fatalf("cross tenant view patch = %d, want 404", got.status)
	}
	if got := h.viewRecords(viewID, other, stranger, ""); got.status != http.StatusNotFound {
		t.Fatalf("cross tenant view records = %d, want 404", got.status)
	}
	if got := h.deleteView(viewID, other, stranger); got.status != http.StatusNotFound {
		t.Fatalf("cross tenant view delete = %d, want 404", got.status)
	}

	h.setViewLimit(tenant, 2)
	if res := h.createView(tableID, tenant, owner, map[string]any{"name": "second", "type": "grid"}); res.status != http.StatusCreated {
		t.Fatalf("create within limit = %d %s", res.status, res.raw)
	}
	over := h.createView(tableID, tenant, owner, map[string]any{"name": "third", "type": "grid"})
	if over.status != http.StatusConflict || over.code() != "limit.view_count_exceeded" {
		t.Fatalf("create over limit = %d %s, want 409 limit.view_count_exceeded", over.status, over.code())
	}
	if details := over.details(); details["resource"] != "limit.view_count" {
		t.Fatalf("limit details = %v", details)
	}
}
