package records_test

import (
	"net/http"
	"testing"
)

// TestHistoryKeepsRecordLevelEvents pins the record lifecycle entries: a delete
// and a restore are history like any cell write, and the history of a deleted
// record stays readable instead of turning into a 404.
func TestHistoryKeepsRecordLevelEvents(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")

	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, owner)
	id := record.str("id")
	if res := h.delete("/v1/tables/"+tableID+"/records/"+id, tenant, owner); res.status != http.StatusNoContent {
		t.Fatalf("delete status = %d body %s", res.status, res.raw)
	}

	deleted := h.get("/v1/records/"+id+"/history", tenant, owner)
	if deleted.status != http.StatusOK {
		t.Fatalf("history of a deleted record status = %d body %s", deleted.status, deleted.raw)
	}
	if kinds := historyKinds(deleted); !kinds["record_deleted"] {
		t.Fatalf("kinds = %v, want record_deleted: %s", kinds, deleted.raw)
	}

	if res := h.post("/v1/tables/"+tableID+"/records/"+id+"/restore", nil, tenant, owner); res.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", res.status, res.raw)
	}
	restored := h.get("/v1/records/"+id+"/history", tenant, owner)
	if restored.status != http.StatusOK {
		t.Fatalf("history status = %d body %s", restored.status, restored.raw)
	}
	kinds := historyKinds(restored)
	if !kinds["record_deleted"] || !kinds["record_restored"] || !kinds["cell_write"] {
		t.Fatalf("kinds = %v, want cell_write, record_deleted and record_restored: %s", kinds, restored.raw)
	}
	// The lifecycle entries carry no field, so field trimming cannot drop them.
	for _, raw := range restored.list("items") {
		entry, _ := raw.(map[string]any)
		if entry["kind"] == "record_deleted" || entry["kind"] == "record_restored" {
			if _, present := entry["field_id"]; present {
				t.Fatalf("record-level entry carries a field id: %s", restored.raw)
			}
		}
	}
}

// historyKinds collects the operation kinds of one history response.
func historyKinds(res apiResponse) map[string]bool {
	kinds := map[string]bool{}
	for _, raw := range res.list("items") {
		entry, _ := raw.(map[string]any)
		kind, _ := entry["kind"].(string)
		kinds[kind] = true
	}
	return kinds
}
