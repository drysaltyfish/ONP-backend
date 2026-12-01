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

// TestTablesAndFieldsPageByOffset pins that the two items-only lists honour
// the offset request they accept: their envelope has no total, so the page
// window is the only pagination signal a client gets.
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
	if _, ok := tables.body["total"]; ok {
		t.Fatalf("tables must not grow a total: %s", tables.raw)
	}
	last := h.get("/v1/apps/"+appID+"/tables?offset=1&limit=10", tenantID, userID)
	if last.status != http.StatusOK {
		t.Fatalf("tables offset: %d %s", last.status, last.raw)
	}
	if got := last.items(); len(got) != 1 || got[0]["id"] != all[1]["id"] {
		t.Fatalf("tables offset page = %v", got)
	}
}
