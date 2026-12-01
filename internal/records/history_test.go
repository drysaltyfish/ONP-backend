package records_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// TestRecordHistoryReturnsOneEntryPerChangedField is the record-level seam: one
// write of three cells answers three entries, each carrying its own old and new
// value and the shared request id, newest first.
func TestRecordHistoryReturnsOneEntryPerChangedField(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	alpha := h.addField(tenant, owner, tableID, data.FieldInput{Name: "甲", Type: fieldtype.Text})
	beta := h.addField(tenant, owner, tableID, data.FieldInput{Name: "乙", Type: fieldtype.Text})
	gamma := h.addField(tenant, owner, tableID, data.FieldInput{Name: "丙", Type: fieldtype.Text})

	record := h.mustCreate(tableID, map[string]any{}, tenant, owner)
	id := record.str("id")
	written := h.patch("/v1/tables/"+tableID+"/records/"+id, map[string]any{
		"data":    map[string]any{alpha.ID: "a", beta.ID: "b", gamma.ID: "c"},
		"version": 1,
	}, tenant, owner)
	if written.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", written.status, written.raw)
	}

	history := h.get("/v1/records/"+id+"/history", tenant, owner)
	if history.status != http.StatusOK {
		t.Fatalf("history status = %d body %s", history.status, history.raw)
	}
	items := history.list("items")
	if len(items) != 3 {
		t.Fatalf("history items = %d, want 3: %s", len(items), history.raw)
	}
	values := map[string]string{alpha.ID: "a", beta.ID: "b", gamma.ID: "c"}
	requestID := ""
	seen := map[string]bool{}
	for i, raw := range items {
		entry, _ := raw.(map[string]any)
		fieldID, _ := entry["field_id"].(string)
		want, ok := values[fieldID]
		if !ok {
			t.Fatalf("entry %d has unexpected field %q: %s", i, fieldID, history.raw)
		}
		seen[fieldID] = true
		if entry["kind"] != "cell_write" {
			t.Fatalf("entry %d kind = %v, want cell_write", i, entry["kind"])
		}
		if entry["record_id"] != id {
			t.Fatalf("entry %d record_id = %v, want %s", i, entry["record_id"], id)
		}
		if after, _ := entry["after"].(string); after != want {
			t.Fatalf("entry %d after = %v, want %q", i, entry["after"], want)
		}
		if before, present := entry["before"]; !present || before != nil {
			t.Fatalf("entry %d before = %v, want null (the cell was empty)", i, before)
		}
		got := entry["request_id"]
		if i == 0 {
			requestID, _ = got.(string)
		}
		if got != requestID || requestID == "" {
			t.Fatalf("entry %d request_id = %v, want the shared %q", i, got, requestID)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("history covers %d fields, want 3: %s", len(seen), history.raw)
	}
}
