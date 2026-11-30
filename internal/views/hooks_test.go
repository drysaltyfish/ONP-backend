package views_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// TestFieldReorderRewritesEveryView covers the F-VEW-005 extension of ticket
// 06: reordering the fields of a table rewrites the field list of every view in
// the same transaction, keeping each field's visibility and column width.
func TestFieldReorderRewritesEveryView(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	primary := h.primaryField(tenant, owner, tableID)
	first := h.addField(tenant, owner, tableID, data.FieldInput{Name: "first", Type: fieldtype.Text})
	second := h.addField(tenant, owner, tableID, data.FieldInput{Name: "second", Type: fieldtype.Text})

	// One view with an explicit, partially hidden and sized field list.
	custom := h.createView(tableID, tenant, owner, map[string]any{
		"name": "自定义", "type": "grid",
		"config": map[string]any{"fields": []any{
			map[string]any{"field": primary.ID, "width": 300},
			map[string]any{"field": second.ID, "hidden": true},
			map[string]any{"field": first.ID, "width": 120},
		}},
	})
	if custom.status != http.StatusCreated {
		t.Fatalf("create custom view: %d %s", custom.status, custom.raw)
	}
	customID := lastID(t, custom)

	// A field added after the views exist is appended by the rewrite.
	third := h.addField(tenant, owner, tableID, data.FieldInput{Name: "third", Type: fieldtype.Text})

	all := h.fields(tenant, owner, tableID)
	ordered := make([]string, 0, len(all))
	ordered = append(ordered, primary.ID, third.ID, second.ID, first.ID)
	for _, field := range all {
		switch field.ID {
		case primary.ID, third.ID, second.ID, first.ID:
		default:
			ordered = append(ordered, field.ID)
		}
	}
	if _, err := h.data.ReorderFields(h.ctx(tenant, owner), tableID, ordered); err != nil {
		t.Fatalf("reorder fields: %v", err)
	}

	for _, listed := range h.listViews(tableID, tenant, owner).items() {
		view, _ := listed.(map[string]any)
		if got := entryFields(view); !equalStrings(got, ordered) {
			t.Fatalf("view %v field order = %v, want %v", view["name"], got, ordered)
		}
	}
	after := h.getView(customID, tenant, owner)
	entries := fieldEntries(after.body)
	byField := map[string]map[string]any{}
	for _, entry := range entries {
		id, _ := entry["field"].(string)
		byField[id] = entry
	}
	if width, _ := byField[second.ID]["width"].(float64); width != 0 {
		t.Fatalf("the second field had no width, got %v", byField[second.ID]["width"])
	}
	if hidden, _ := byField[second.ID]["hidden"].(bool); !hidden {
		t.Fatalf("the hidden flag was lost: %v", byField[second.ID])
	}
	if width, _ := byField[first.ID]["width"].(float64); width != 120 {
		t.Fatalf("the column width was lost: %v", byField[first.ID])
	}
	if width, _ := byField[primary.ID]["width"].(float64); width != 300 {
		t.Fatalf("the column width was lost: %v", byField[primary.ID])
	}

	// Afterwards a view may still choose its own order.
	res := h.patchView(customID, tenant, owner, map[string]any{
		"config": map[string]any{"fields": []any{
			map[string]any{"field": first.ID, "width": 120},
			map[string]any{"field": primary.ID, "width": 300},
		}},
	})
	if res.status != http.StatusOK {
		t.Fatalf("patch field order: %d %s", res.status, res.raw)
	}
	if got := entryFields(res.body); !equalStrings(got, []string{first.ID, primary.ID}) {
		t.Fatalf("independent order = %v", got)
	}
}

// TestViewConfigValidation pins the save-time validation of the configuration
// that does not need a deleted field: the DSL, the sort cap, the field list and
// the display bounds.
func TestViewConfigValidation(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "Alpha")
	primary := h.primaryField(tenant, owner, tableID)
	extra := h.addField(tenant, owner, tableID, data.FieldInput{Name: "extra", Type: fieldtype.Text})
	third := h.addField(tenant, owner, tableID, data.FieldInput{Name: "third", Type: fieldtype.Text})

	cases := []struct {
		name   string
		config map[string]any
		code   string
	}{
		{"deep-filter", map[string]any{"filter": map[string]any{"field": primary.ID, "op": "bogus"}}, "validation.operator_not_supported"},
		{"bad-filter-shape", map[string]any{"filter": map[string]any{"and": []any{}}}, "validation.invalid"},
		{"duplicate-field", map[string]any{"fields": []any{
			map[string]any{"field": primary.ID}, map[string]any{"field": primary.ID},
		}}, "validation.invalid"},
		{"width-too-small", map[string]any{"fields": []any{
			map[string]any{"field": primary.ID, "width": 1},
		}}, "validation.invalid"},
		{"width-too-large", map[string]any{"fields": []any{
			map[string]any{"field": primary.ID, "width": 5000},
		}}, "validation.invalid"},
		{"bad-row-height", map[string]any{"row_height": "huge"}, "validation.invalid"},
		{"too-many-sort-keys", map[string]any{"sort": []any{
			map[string]any{"field": primary.ID, "direction": "asc"},
			map[string]any{"field": extra.ID, "direction": "asc"},
			map[string]any{"field": third.ID, "direction": "asc"},
			map[string]any{"field": primary.ID, "direction": "desc"},
		}}, "validation.invalid"},
		{"unknown-section", map[string]any{"colours": true}, "validation.invalid"},
	}
	for _, c := range cases {
		res := h.createView(tableID, tenant, owner, map[string]any{
			"name": c.name, "type": "grid", "config": c.config,
		})
		if res.status != http.StatusUnprocessableEntity || res.code() != c.code {
			t.Fatalf("%s: %d %s, want 422 %s", c.name, res.status, res.code(), c.code)
		}
	}

	// Three sort keys are the cap, and they are stored as sent.
	sorted := h.createView(tableID, tenant, owner, map[string]any{
		"name": "三键排序", "type": "grid",
		"config": map[string]any{"sort": []any{
			map[string]any{"field": primary.ID, "direction": "asc"},
			map[string]any{"field": extra.ID, "direction": "desc"},
			map[string]any{"field": third.ID, "direction": "asc"},
		}},
	})
	if sorted.status != http.StatusCreated {
		t.Fatalf("three sort keys = %d %s", sorted.status, sorted.raw)
	}

	// A valid configuration with widths, a filter and a row height is stored
	// as sent.
	ok := h.createView(tableID, tenant, owner, map[string]any{
		"name": "合法", "type": "grid",
		"config": map[string]any{
			"filter":     map[string]any{"or": []any{map[string]any{"field": primary.ID, "op": "is_not_empty"}}},
			"row_height": "medium",
			"fields": []any{
				map[string]any{"field": extra.ID, "width": 200},
				map[string]any{"field": primary.ID},
			},
		},
	})
	if ok.status != http.StatusCreated {
		t.Fatalf("valid config = %d %s", ok.status, ok.raw)
	}
	config := configOf(ok.body)
	if height, _ := config["row_height"].(string); height != "medium" {
		t.Fatalf("row height = %v", config["row_height"])
	}
}

// TestViewPermissionInheritance checks that view actions come from the
// application and table bindings: a caller without view:manage may read but not
// create, and a caller without any table grant cannot list views.
func TestViewPermissionInheritance(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	reader := h.user(tenant, "reader")
	outsider := h.user(tenant, "outsider")
	appID, tableID := h.newApp(tenant, owner, "Alpha")
	h.scopedRole(tenant, owner, appID, tableID, reader, map[string][]string{
		"table":  {"read"},
		"view":   {"read"},
		"record": {"read"},
	}, nil, nil)

	if res := h.listViews(tableID, tenant, reader); res.status != http.StatusOK {
		t.Fatalf("reader list = %d %s", res.status, res.raw)
	}
	if res := h.createView(tableID, tenant, reader, map[string]any{"name": "nope", "type": "grid"}); res.status != http.StatusForbidden {
		t.Fatalf("reader create = %d %s, want 403", res.status, res.raw)
	}
	if res := h.listViews(tableID, tenant, outsider); res.status != http.StatusForbidden {
		t.Fatalf("outsider list = %d %s, want 403", res.status, res.raw)
	}
	viewID := h.listViews(tableID, tenant, owner).item(0)["id"].(string)
	if res := h.patchView(viewID, tenant, reader, map[string]any{"name": "nope"}); res.status != http.StatusForbidden {
		t.Fatalf("reader patch = %d %s, want 403", res.status, res.raw)
	}
	if res := h.deleteView(viewID, tenant, reader); res.status != http.StatusForbidden {
		t.Fatalf("reader delete = %d %s, want 403", res.status, res.raw)
	}
}
