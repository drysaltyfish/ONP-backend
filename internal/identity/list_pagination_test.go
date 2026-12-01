package identity_test

import (
	"net/http"
	"testing"
)

// TestOffsetListsRejectCursor covers the three offset-paged identity lists.
// A cursor is a form these resources do not implement, so it is refused even
// when the request carries an offset as well.
func TestOffsetListsRejectCursor(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")

	cases := map[string]struct {
		path  string
		token string
	}{
		"users":   {path: "/v1/users", token: admin},
		"groups":  {path: "/v1/groups", token: admin},
		"tenants": {path: "/v1/tenants", token: platform},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for _, query := range []string{"?cursor=abc", "?offset=0&cursor=abc"} {
				res := h.get(tc.path+query, tc.token)
				if res.status != http.StatusUnprocessableEntity {
					t.Fatalf("%s%s = %d %v, want 422", tc.path, query, res.status, res.body)
				}
				if got := res.code(); got != "pagination.cursor_unsupported" {
					t.Fatalf("%s%s code = %q, want pagination.cursor_unsupported", tc.path, query, got)
				}
			}
		})
	}
}
