package httpx_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
)

// TestPublicPathsMatchParameterisedRoutes pins the public set to the route
// pattern, not to the literal path it was declared with. A route registered as
// "/public/{share_id}" is public for every concrete value of that parameter;
// comparing the registration key against r.URL.Path made such a route answer
// 401 even though the table declared it open.
func TestPublicPathsMatchParameterisedRoutes(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) {}
	routes := httpx.Routes{
		httpx.Get("/public/{share_id}", h).Public(),
		httpx.Get("/tables/{table_id}/records", h).Public(),
		httpx.Get("/private/{share_id}", h),
		httpx.Get("/public/static", h).Public(),
	}
	public := routes.PublicPaths()
	for _, c := range []struct {
		name, method, path string
		want               bool
	}{
		{"parameterised public route", http.MethodGet, "/v1/public/abc123", true},
		{"nested parameterised public route", http.MethodGet, "/v1/tables/tbl_1/records", true},
		{"literal public route", http.MethodGet, "/v1/public/static", true},
		{"same path under another method", http.MethodPost, "/v1/public/abc123", false},
		{"private sibling", http.MethodGet, "/v1/private/abc123", false},
		{"extra segment", http.MethodGet, "/v1/public/abc123/extra", false},
		{"empty parameter", http.MethodGet, "/v1/public/", false},
		{"unrelated path", http.MethodGet, "/v1/apps", false},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		if got := public(req); got != c.want {
			t.Errorf("%s: public(%s %s) = %v, want %v", c.name, c.method, c.path, got, c.want)
		}
	}
}
