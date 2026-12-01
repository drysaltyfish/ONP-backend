package data_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// groupIndexName is the name the field index lifecycle gives the aggregate group
// index of a field. It mirrors migration 0012 so a field added through the API
// and a field covered by the migration get the same index.
func groupIndexName(tableID, fieldID string) string {
	return "gidx_" + strings.ToLower(tableID) + "_" + strings.ToLower(fieldID)
}

// indexDefinition reads the rendered DDL of one index.
func (h *harness) indexDefinition(t *testing.T, name string) string {
	t.Helper()
	var definition string
	if err := h.pool.QueryRow(context.Background(),
		"SELECT indexdef FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1", name).Scan(&definition); err != nil {
		t.Fatalf("index definition of %s: %v", name, err)
	}
	return definition
}

// TestGroupIndexLifecycleFollowsTheField pins the index half of ticket 06: a
// field whose values a view can group by gets the aggregate group index the
// migration creates for the fields that already existed, the index follows a
// type change, and deleting the field removes it.
func TestGroupIndexLifecycleFollowsTheField(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")

	stage := h.createField(tableID, tenantID, alice, map[string]any{
		"name": "stage", "type": "single_select",
		"options": []map[string]any{{"name": "A"}, {"name": "B"}},
	})
	if stage.status != http.StatusCreated {
		t.Fatalf("create select field: %d %s", stage.status, stage.raw)
	}
	stageID := stage.str("id")
	stageIndex := groupIndexName(tableID, stageID)
	if !h.indexExists(t, stageIndex) {
		t.Fatalf("a select field must carry its group index")
	}
	// The index is the migration's: the whole JSON value of the field, scoped to
	// the table and partial on the active rows.
	definition := h.indexDefinition(t, stageIndex)
	for _, want := range []string{"(table_id, ((data -> '" + stageID + "'::text)))", "deleted_at IS NULL"} {
		if !strings.Contains(definition, want) {
			t.Fatalf("group index definition = %s, want %s", definition, want)
		}
	}

	// A type without a groupable value carries no group index.
	note := h.createField(tableID, tenantID, alice, map[string]any{"name": "note", "type": "text"})
	if note.status != http.StatusCreated {
		t.Fatalf("create text field: %d %s", note.status, note.raw)
	}
	noteID := note.str("id")
	if h.indexExists(t, groupIndexName(tableID, noteID)) {
		t.Fatalf("a text field must not carry a group index")
	}

	// A conversion in and out of a groupable type follows the same rule.
	if res := h.patch("/v1/tables/"+tableID+"/fields/"+stageID, map[string]any{"type": "text"}, tenantID, alice); res.status != http.StatusOK {
		t.Fatalf("select -> text: %d %s", res.status, res.raw)
	}
	if h.indexExists(t, stageIndex) {
		t.Fatalf("the group index must be dropped when the type stops being groupable")
	}
	if res := h.patch("/v1/tables/"+tableID+"/fields/"+noteID,
		map[string]any{"type": "single_select", "options": []map[string]any{{"name": "A"}}}, tenantID, alice); res.status != http.StatusOK {
		t.Fatalf("text -> select: %d %s", res.status, res.raw)
	}
	if !h.indexExists(t, groupIndexName(tableID, noteID)) {
		t.Fatalf("the group index must be created when the type becomes groupable")
	}

	// Deleting the field removes its group index with the rest of its indexes.
	if res := h.delete("/v1/tables/"+tableID+"/fields/"+noteID, tenantID, alice); res.status != http.StatusNoContent {
		t.Fatalf("delete field: %d %s", res.status, res.raw)
	}
	if h.indexExists(t, groupIndexName(tableID, noteID)) {
		t.Fatalf("a deleted field must not keep its group index")
	}
}
