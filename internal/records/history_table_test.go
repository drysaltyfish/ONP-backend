package records_test

import (
	"net/http"
	"testing"
	"time"
)

// TestTableHistoryFiltersAndPages is the table-level seam: the same operation
// log answers by time range, by actor and by record, and pages by offset with a
// correct total.
func TestTableHistoryFiltersAndPages(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	editor := h.user(tenant, "editor")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	h.roleWithScope(tenant, owner, appID, tableID, editor,
		map[string][]string{"record": {"read", "update"}}, nil, nil)

	base := h.clock.Now()
	h.clock.Set(base)
	recordA := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, owner)

	h.clock.Set(base.Add(time.Hour))
	updated := h.patch("/v1/tables/"+tableID+"/records/"+recordA.str("id"),
		map[string]any{"data": map[string]any{title.ID: "a2"}, "version": 1}, tenant, editor)
	if updated.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", updated.status, updated.raw)
	}

	h.clock.Set(base.Add(2 * time.Hour))
	h.mustCreate(tableID, map[string]any{title.ID: "b"}, tenant, owner)

	history := h.get("/v1/tables/"+tableID+"/history", tenant, owner)
	if history.status != http.StatusOK {
		t.Fatalf("table history status = %d body %s", history.status, history.raw)
	}
	if got := len(history.list("items")); got != 3 {
		t.Fatalf("table history items = %d, want 3: %s", got, history.raw)
	}
	if got := history.number("total"); got != 3 {
		t.Fatalf("table history total = %d, want 3", got)
	}

	// Newest first: the second create carries the latest sequence.
	first, _ := history.list("items")[0].(map[string]any)
	if first["after"] != "b" {
		t.Fatalf("first entry = %v, want the newest write: %s", first["after"], history.raw)
	}

	cases := []struct {
		name  string
		query string
		want  int
	}{
		{"actor", "?actor_id=" + editor, 1},
		{"record", "?record_id=" + recordA.str("id"), 2},
		{"from", "?from=" + base.Add(time.Hour).Format(time.RFC3339), 2},
		{"to", "?to=" + base.Format(time.RFC3339), 1},
		{"window", "?from=" + base.Format(time.RFC3339) + "&to=" + base.Add(time.Hour).Format(time.RFC3339), 2},
	}
	for _, tc := range cases {
		res := h.get("/v1/tables/"+tableID+"/history"+tc.query, tenant, owner)
		if res.status != http.StatusOK {
			t.Fatalf("%s: status = %d body %s", tc.name, res.status, res.raw)
		}
		if got := len(res.list("items")); got != tc.want {
			t.Fatalf("%s: items = %d, want %d: %s", tc.name, got, tc.want, res.raw)
		}
		if got := res.number("total"); got != int64(tc.want) {
			t.Fatalf("%s: total = %d, want %d", tc.name, got, tc.want)
		}
	}

	page := h.get("/v1/tables/"+tableID+"/history?limit=2&offset=1", tenant, owner)
	if page.status != http.StatusOK {
		t.Fatalf("paged status = %d body %s", page.status, page.raw)
	}
	if got := len(page.list("items")); got != 2 {
		t.Fatalf("paged items = %d, want 2: %s", got, page.raw)
	}
	if got := page.number("total"); got != 3 {
		t.Fatalf("paged total = %d, want 3", got)
	}
}
