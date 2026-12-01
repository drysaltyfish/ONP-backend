package data_test

import (
	"net/http"
	"testing"
)

// TestOffsetListsRejectCursor covers the three offset-paged data lists. A
// cursor is a form these resources do not implement: serving the first page
// instead would look to the client like the end of the list. The rejection
// holds even when an offset is supplied too, because the cursor is the
// offending parameter.
func TestOffsetListsRejectCursor(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	userID := h.user(tenantID, "alice")
	appID, tableID, _ := h.appTree(tenantID, userID, "分页")

	cases := map[string]string{
		"apps":   "/v1/apps",
		"tables": "/v1/apps/" + appID + "/tables",
		"fields": "/v1/tables/" + tableID + "/fields",
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			for _, query := range []string{"?cursor=abc", "?offset=0&cursor=abc"} {
				res := h.get(path+query, tenantID, userID)
				if res.status != http.StatusUnprocessableEntity {
					t.Fatalf("%s%s = %d %s, want 422", path, query, res.status, res.raw)
				}
				if got := res.code(); got != "pagination.cursor_unsupported" {
					t.Fatalf("%s%s code = %q, want pagination.cursor_unsupported", path, query, got)
				}
			}
		})
	}
}

// TestTablesAndFieldsPageByOffset pins that the two lists honour the offset
// request and report the total. Without the total a truncated page would hide
// the remaining tables/fields with no signal to the client.
func TestTablesAndFieldsPageByOffset(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	userID := h.user(tenantID, "alice")
	appID, tableID, fields := h.appTree(tenantID, userID, "分页")
	if len(fields) != 5 {
		t.Fatalf("default fields = %d, want 5", len(fields))
	}

	first := h.get("/v1/tables/"+tableID+"/fields?limit=2", tenantID, userID)
	if first.status != http.StatusOK {
		t.Fatalf("fields first page: %d %s", first.status, first.raw)
	}
	if got := first.items(); len(got) != 2 || got[0]["id"] != fields[0]["id"] {
		t.Fatalf("fields first page = %v", got)
	}
	if got := first.body["total"]; got != float64(5) {
		t.Fatalf("fields total = %v, want 5 (%s)", got, first.raw)
	}
	second := h.get("/v1/tables/"+tableID+"/fields?limit=2&offset=2", tenantID, userID)
	if second.status != http.StatusOK {
		t.Fatalf("fields second page: %d %s", second.status, second.raw)
	}
	if got := second.items(); len(got) != 2 || got[0]["id"] != fields[2]["id"] {
		t.Fatalf("fields second page = %v", got)
	}

	// A second table makes the offset window observable on the tables list.
	if res := h.createTable(appID, tenantID, userID, "second", nil); res.status != http.StatusCreated {
		t.Fatalf("create table: %d %s", res.status, res.raw)
	}
	tables := h.get("/v1/apps/"+appID+"/tables", tenantID, userID)
	if tables.status != http.StatusOK {
		t.Fatalf("tables: %d %s", tables.status, tables.raw)
	}
	all := tables.items()
	if len(all) != 2 {
		t.Fatalf("tables = %d, want 2", len(all))
	}
	if got := tables.body["total"]; got != float64(2) {
		t.Fatalf("tables total = %v, want 2 (%s)", got, tables.raw)
	}
	last := h.get("/v1/apps/"+appID+"/tables?offset=1&limit=10", tenantID, userID)
	if last.status != http.StatusOK {
		t.Fatalf("tables offset: %d %s", last.status, last.raw)
	}
	if got := last.items(); len(got) != 1 || got[0]["id"] != all[1]["id"] {
		t.Fatalf("tables offset page = %v", got)
	}
}

// TestOffsetListCursorUnsupportedDetailsNamesTheParameter pins ADR-0007 at the
// HTTP edge: the 422 that refuses an unsupported pagination form names the
// offending parameter in details.fields.
func TestOffsetListCursorUnsupportedDetailsNamesTheParameter(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	userID := h.user(tenantID, "alice")

	res := h.get("/v1/apps?cursor=abc", tenantID, userID)
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d %s, want 422", res.status, res.raw)
	}
	fields, ok := res.details()["fields"].([]any)
	if !ok || len(fields) != 1 {
		t.Fatalf("details.fields = %#v, want one entry", res.details()["fields"])
	}
	field, _ := fields[0].(map[string]any)
	if field["field"] != "cursor" {
		t.Fatalf("field = %v, want cursor", field["field"])
	}
	if reason, _ := field["reason"].(string); reason == "" {
		t.Fatal("details.fields must carry a reason")
	}
}
