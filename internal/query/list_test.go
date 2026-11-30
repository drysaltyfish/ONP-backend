package query_test

import (
	"net/http"
	"net/url"
	"testing"
)

// fixture is one tenant with an application, a table and an owner.
type fixture struct {
	tenant  string
	owner   string
	table   string
	app     string
	primary string
}

func newFixture(t *testing.T, h *harness) fixture {
	t.Helper()
	tenantID := h.tenant("acme-" + testIDs.New())
	owner := h.user(tenantID, "owner-"+testIDs.New())
	appID, tableID := h.newApp(tenantID, owner, "App"+testIDs.New())
	primary := h.primaryField(tenantID, owner, tableID)
	return fixture{tenant: tenantID, owner: owner, table: tableID, app: appID, primary: primary.ID}
}

// seedRecords creates n records whose primary value carries the index.
func seedRecords(t *testing.T, h *harness, f fixture, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		record := h.mustCreate(f.table, f.tenant, f.owner, map[string]any{
			f.primary: "row-" + strconvItoa(i),
		})
		ids = append(ids, record["id"].(string))
	}
	return ids
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

// TestListReturnsCreationOrderWithTotal pins the offset mode: creation order,
// a total under the same predicate and no cursor requirement.
func TestListReturnsCreationOrderWithTotal(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	ids := seedRecords(t, h, f, 5)

	res := h.get("/v1/tables/"+f.table+"/records", f.tenant, f.owner)
	if res.status != http.StatusOK {
		t.Fatalf("list = %d %s", res.status, res.raw)
	}
	got := recordIDs(res)
	if len(got) != 5 {
		t.Fatalf("items = %v", got)
	}
	for i := range ids {
		if got[i] != ids[i] {
			t.Fatalf("list order = %v, want %v", got, ids)
		}
	}
	if total, ok := res.body["total"].(float64); !ok || int(total) != 5 {
		t.Fatalf("total = %v", res.body["total"])
	}
	if _, present := res.body["next_cursor"]; present {
		t.Fatalf("a complete page must omit next_cursor: %s", res.raw)
	}
}

// TestListOffsetModePaginates walks the offset mode and checks the page sizes.
func TestListOffsetModePaginates(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 5)

	first := h.get("/v1/tables/"+f.table+"/records?limit=2", f.tenant, f.owner)
	if len(first.items()) != 2 {
		t.Fatalf("page 1 = %d items", len(first.items()))
	}
	if total, _ := first.body["total"].(float64); int(total) != 5 {
		t.Fatalf("total = %v", first.body["total"])
	}
	last := h.get("/v1/tables/"+f.table+"/records?limit=2&offset=4", f.tenant, f.owner)
	if len(last.items()) != 1 {
		t.Fatalf("page 3 = %d items", len(last.items()))
	}
}

// TestCursorModeHasNoDuplicates walks every page through next_cursor and checks
// each existing record is returned exactly once.
func TestCursorModeHasNoDuplicates(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	ids := seedRecords(t, h, f, 5)

	seen := make([]string, 0, len(ids))
	cursor := ""
	for page := 0; page < 10; page++ {
		path := "/v1/tables/" + f.table + "/records?limit=2"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		res := h.get(path, f.tenant, f.owner)
		if res.status != http.StatusOK {
			t.Fatalf("page %d = %d %s", page, res.status, res.raw)
		}
		for _, id := range recordIDs(res) {
			if hasID(seen, id) {
				t.Fatalf("record %s repeated across pages: %v", id, seen)
			}
			seen = append(seen, id)
		}
		if cursor != "" {
			if _, present := res.body["total"]; present {
				t.Fatalf("cursor mode must not return total: %s", res.raw)
			}
		}
		next, _ := res.body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != len(ids) {
		t.Fatalf("cursor walk returned %v, want %v", seen, ids)
	}
}

// TestListHidesDeletedRecordsAndTables pins the default filters of the read path.
func TestListHidesDeletedRecordsAndTables(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	ids := seedRecords(t, h, f, 2)
	if res := h.do(request{method: http.MethodDelete, path: "/v1/tables/" + f.table + "/records/" + ids[0], tenant: f.tenant, user: f.owner}); res.status != http.StatusNoContent {
		t.Fatalf("delete = %d %s", res.status, res.raw)
	}
	res := h.get("/v1/tables/"+f.table+"/records", f.tenant, f.owner)
	if got := recordIDs(res); len(got) != 1 || got[0] != ids[1] {
		t.Fatalf("deleted record must not appear: %v", got)
	}
	if total, _ := res.body["total"].(float64); int(total) != 1 {
		t.Fatalf("total must count the visible rows only: %v", res.body["total"])
	}

	if res := h.do(request{method: http.MethodDelete, path: "/v1/tables/" + f.table, tenant: f.tenant, user: f.owner}); res.status != http.StatusNoContent {
		t.Fatalf("delete table = %d %s", res.status, res.raw)
	}
	if res := h.get("/v1/tables/"+f.table+"/records", f.tenant, f.owner); res.status != http.StatusNotFound {
		t.Fatalf("deleted table = %d %s", res.status, res.raw)
	}
}

// TestListIsTenantScoped keeps a cross-tenant read at 404.
func TestListIsTenantScoped(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 1)
	otherTenant := h.tenant("other-" + testIDs.New())
	other := h.user(otherTenant, "intruder-"+testIDs.New())
	if res := h.get("/v1/tables/"+f.table+"/records", otherTenant, other); res.status != http.StatusNotFound {
		t.Fatalf("cross tenant list = %d %s", res.status, res.raw)
	}
	if res := h.get("/v1/tables/"+f.table, otherTenant, other); res.status != http.StatusNotFound {
		t.Fatalf("cross tenant table = %d %s", res.status, res.raw)
	}
}

// TestListRejectsBadPagination pins the pagination error codes.
func TestListRejectsBadPagination(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 1)
	if res := h.get("/v1/tables/"+f.table+"/records?offset=0&cursor=abc", f.tenant, f.owner); res.status != 422 || res.code() != "validation.invalid" {
		t.Fatalf("offset+cursor = %d %s", res.status, res.raw)
	}
	if res := h.get("/v1/tables/"+f.table+"/records?limit=0", f.tenant, f.owner); res.status != 422 {
		t.Fatalf("limit=0 = %d %s", res.status, res.raw)
	}
	if res := h.get("/v1/tables/"+f.table+"/records?limit=1001", f.tenant, f.owner); res.status != 422 || res.code() != "limit.page_size_exceeded" {
		t.Fatalf("limit=1001 = %d %s", res.status, res.raw)
	}
	h.setPageLimit(f.tenant, 10)
	if res := h.get("/v1/tables/"+f.table+"/records?limit=11", f.tenant, f.owner); res.status != 422 || res.code() != "limit.page_size_exceeded" {
		t.Fatalf("limit over the tenant cap = %d %s", res.status, res.raw)
	}
	if res := h.get("/v1/tables/"+f.table+"/records?limit=10", f.tenant, f.owner); res.status != http.StatusOK {
		t.Fatalf("limit at the tenant cap = %d %s", res.status, res.raw)
	}
}
