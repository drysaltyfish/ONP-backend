package views_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
)

// TestViewNameUniqueness checks the per-table uniqueness of active view names:
// a duplicate creation and a duplicate rename are both refused with the same
// conflict code, and the default view name is already taken.
func TestViewNameUniqueness(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	appID, tableID := h.newApp(tenant, owner, "Alpha")

	dup := h.createView(tableID, tenant, owner, map[string]any{"name": "表格", "type": "grid"})
	if dup.status != http.StatusConflict || dup.code() != "view.name_conflict" {
		t.Fatalf("duplicate create = %d %s, want 409 view.name_conflict", dup.status, dup.code())
	}
	second := h.createView(tableID, tenant, owner, map[string]any{"name": "second", "type": "grid"})
	if second.status != http.StatusCreated {
		t.Fatalf("create second view: %d %s", second.status, second.raw)
	}
	// The stored name comparison is case insensitive, like the other names.
	renamed := h.patchView(lastID(t, second), tenant, owner, map[string]any{"name": "表格"})
	if renamed.status != http.StatusConflict || renamed.code() != "view.name_conflict" {
		t.Fatalf("duplicate rename = %d %s, want 409 view.name_conflict", renamed.status, renamed.code())
	}
	// Renaming a view to its own name is not a conflict.
	same := h.patchView(lastID(t, second), tenant, owner, map[string]any{"name": "second"})
	if same.status != http.StatusOK {
		t.Fatalf("rename to itself = %d %s", same.status, same.raw)
	}

	// Views do not leak between tables of the same application.
	other, err := h.data.CreateTable(h.ctx(tenant, owner), appID, data.TableInput{Name: "Other"})
	if err != nil {
		t.Fatalf("create second table: %v", err)
	}
	list := h.listViews(other.ID, tenant, owner)
	if len(list.items()) != 1 || list.item(0)["name"] != "表格" {
		t.Fatalf("the other table lists %v", list.items())
	}
	for _, view := range list.items() {
		entry, _ := view.(map[string]any)
		if entry["table_id"] == tableID {
			t.Fatalf("a view of another table leaked into the list: %v", entry)
		}
	}
}
