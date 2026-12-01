package records_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// TestHistoryOmitsUnreadableFields pins the trimming contract: an entry of a
// field the caller may not read is omitted entirely, the response says which
// fields it withheld, and the old or new value never reaches the wire.
func TestHistoryOmitsUnreadableFields(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	reader := h.user(tenant, "reader")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	note := h.addField(tenant, owner, tableID, data.FieldInput{Name: "备注", Type: fieldtype.Text})
	h.roleWithScope(tenant, owner, appID, tableID, reader,
		map[string][]string{"record": {"read"}}, nil,
		map[string]any{note.ID: map[string]any{"read": false}})

	record := h.mustCreate(tableID, map[string]any{title.ID: "public"}, tenant, owner)
	id := record.str("id")
	written := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{note.ID: "classified"}, "version": 1}, tenant, owner)
	if written.status != http.StatusOK {
		t.Fatalf("write secret status = %d body %s", written.status, written.raw)
	}

	for _, path := range []string{
		"/v1/records/" + id + "/history",
		"/v1/tables/" + tableID + "/history",
	} {
		res := h.get(path, tenant, reader)
		if res.status != http.StatusOK {
			t.Fatalf("%s: status = %d body %s", path, res.status, res.raw)
		}
		items := res.list("items")
		if len(items) == 0 {
			t.Fatalf("%s: expected the readable title entry: %s", path, res.raw)
		}
		for _, raw := range items {
			entry, _ := raw.(map[string]any)
			if entry["field_id"] == note.ID {
				t.Fatalf("%s: returned an entry of an unreadable field: %s", path, res.raw)
			}
		}
		omitted, _ := res.body["fields_omitted"].([]any)
		if len(omitted) != 1 || omitted[0] != note.ID {
			t.Fatalf("%s: fields_omitted = %v, want [%s]", path, res.body["fields_omitted"], note.ID)
		}
		if strings.Contains(string(res.raw), "classified") {
			t.Fatalf("%s: leaked the unreadable value: %s", path, res.raw)
		}
	}
}

// TestTableHistoryAppliesTheRowPredicate keeps history behind the same row
// scope as the record list: a scoped caller sees no entry of a row it cannot
// read, and the record-level read of that row stays a 404.
func TestTableHistoryAppliesTheRowPredicate(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	scoped := h.user(tenant, "scoped")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	status := h.addField(tenant, owner, tableID, data.FieldInput{
		Name: "状态", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "o1", Name: "Open"}, {ID: "o2", Name: "Closed"}},
	})
	h.roleWithScope(tenant, owner, appID, tableID, scoped,
		map[string][]string{"record": {"read"}},
		map[string]any{"field": status.ID, "op": "eq", "value": "o1"}, nil)

	inside := h.mustCreate(tableID, map[string]any{title.ID: "inside", status.ID: "o1"}, tenant, owner)
	outside := h.mustCreate(tableID, map[string]any{title.ID: "outside", status.ID: "o2"}, tenant, owner)

	history := h.get("/v1/tables/"+tableID+"/history", tenant, scoped)
	if history.status != http.StatusOK {
		t.Fatalf("table history status = %d body %s", history.status, history.raw)
	}
	for _, raw := range history.list("items") {
		entry, _ := raw.(map[string]any)
		if entry["record_id"] == outside.str("id") {
			t.Fatalf("history leaked an out-of-scope row: %s", history.raw)
		}
	}
	// The in-scope record wrote two cells; the out-of-scope one wrote two more,
	// which the row predicate keeps out of the count as well as out of the page.
	if got := history.number("total"); got != 2 {
		t.Fatalf("table history total = %d, want 2: %s", got, history.raw)
	}
	if len(history.list("items")) != 2 {
		t.Fatalf("table history items = %d, want 2: %s", len(history.list("items")), history.raw)
	}
	if !strings.Contains(string(history.raw), inside.str("id")) {
		t.Fatalf("history dropped the in-scope row: %s", history.raw)
	}

	denied := h.get("/v1/records/"+outside.str("id")+"/history", tenant, scoped)
	if denied.status != http.StatusNotFound {
		t.Fatalf("out-of-scope record history status = %d, want 404: %s", denied.status, denied.raw)
	}
}
