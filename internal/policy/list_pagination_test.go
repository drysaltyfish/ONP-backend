package policy_test

import (
	"net/http"
	"testing"
)

// TestOffsetListsRejectCursor covers the two offset-paged policy lists. A
// cursor is a form these resources do not implement, so it is refused even
// when the request carries an offset as well.
func TestOffsetListsRejectCursor(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	app := h.app(tenant, owner)

	cases := map[string]string{
		"roles":    "/v1/apps/" + app + "/roles",
		"bindings": "/v1/apps/" + app + "/role-bindings",
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			for _, query := range []string{"?cursor=abc", "?offset=0&cursor=abc"} {
				res := h.do("GET", path+query, nil, tenant, owner, "member")
				if res.status != http.StatusUnprocessableEntity {
					t.Fatalf("%s%s = %d %v, want 422", path, query, res.status, res.body)
				}
				if got := res.code(); got != "pagination.cursor_unsupported" {
					t.Fatalf("%s%s code = %q, want pagination.cursor_unsupported", path, query, got)
				}
			}
		})
	}
}

// TestOffsetListReportsTotal pins that an offset page still reports the total
// it has always reported, so the migration to pagination.Page changed no JSON.
func TestOffsetListReportsTotal(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	app := h.app(tenant, owner)

	res := h.do("GET", "/v1/apps/"+app+"/roles", nil, tenant, owner, "member")
	if res.status != http.StatusOK {
		t.Fatalf("list roles = %d %v", res.status, res.body)
	}
	items := res.items()
	total, ok := res.body["total"].(float64)
	if !ok {
		t.Fatalf("roles list must report total: %v", res.body)
	}
	if int(total) != len(items) || len(items) == 0 {
		t.Fatalf("roles total = %v, items = %d", total, len(items))
	}
	if _, present := res.body["next_cursor"]; present {
		t.Fatalf("offset list must not report next_cursor: %v", res.body)
	}
}
