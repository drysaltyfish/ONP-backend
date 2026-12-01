package httpx_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/go-chi/chi/v5"
)

// TestRoutesMountRegistersEveryEntry locks the contract of a route table:
// Mount registers exactly the listed method+path pairs, so the router keeps
// answering 405 for a known path under another method and 404 for a path no
// slice declares.
func TestRoutesMountRegistersEveryEntry(t *testing.T) {
	var hits []string
	record := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			hits = append(hits, name+"|"+httpx.PathParam(r, "table_id"))
			w.WriteHeader(http.StatusNoContent)
		}
	}
	routes := httpx.Routes{
		httpx.Get("/tables/{table_id}/records", record("list")),
		httpx.Post("/tables/{table_id}/records", record("create")),
	}
	r := chi.NewRouter()
	r.Route("/v1", func(v1 chi.Router) { routes.Mount(v1) })

	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/v1/tables/tbl_1/records", http.StatusNoContent},
		{http.MethodPost, "/v1/tables/tbl_2/records", http.StatusNoContent},
		{http.MethodPatch, "/v1/tables/tbl_1/records", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/tables/tbl_1/fields", http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("%s %s: got status %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
	if len(hits) != 2 || hits[0] != "list|tbl_1" || hits[1] != "create|tbl_2" {
		t.Fatalf("handlers saw %v, want the path parameter decoded per route", hits)
	}
}

// TestRouteConstructorsDefaultToAuthRequired asserts only an explicit Public
// marks a route as self-authenticating.
func TestRouteConstructorsDefaultToAuthRequired(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) {}
	for name, route := range map[string]httpx.Route{
		"get":    httpx.Get("/apps", h),
		"post":   httpx.Post("/apps", h),
		"put":    httpx.Put("/apps/{app_id}", h),
		"patch":  httpx.Patch("/apps/{app_id}", h),
		"delete": httpx.Delete("/apps/{app_id}", h),
	} {
		if route.Auth != httpx.AuthRequired {
			t.Errorf("%s route defaults to Auth %d, want AuthRequired", name, route.Auth)
		}
	}
	if route := httpx.Post("/auth/login", h).Public(); route.Auth != httpx.AuthNone {
		t.Fatalf("Public() must mark the route AuthNone, got %d", route.Auth)
	}
}

// TestRoutesPublicPathsMatchesOnlyAuthNoneEntries locks the public set to the
// Auth column: the same path under another method stays private.
func TestRoutesPublicPathsMatchesOnlyAuthNoneEntries(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) {}
	routes := httpx.Routes{
		httpx.Post("/auth/login", h).Public(),
		httpx.Post("/auth/refresh", h),
		httpx.Get("/collab", h).Public(),
	}
	public := routes.PublicPaths()
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodPost, "/v1/auth/login", true},
		{http.MethodGet, "/v1/auth/login", false},
		{http.MethodPost, "/v1/auth/refresh", false},
		{http.MethodGet, "/v1/collab", true},
		{http.MethodGet, "/v1/collab/", false},
		{http.MethodGet, "/v1/apps", false},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		if got := public(req); got != c.want {
			t.Errorf("public(%s %s) = %v, want %v", c.method, c.path, got, c.want)
		}
	}
}

// TestRoutesValidateRejectsMalformedTables keeps the table usable as a single
// source of truth: the composition root refuses to start on a malformed entry
// instead of panicking inside the router.
func TestRoutesValidateRejectsMalformedTables(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) {}
	for _, c := range []struct {
		name   string
		routes httpx.Routes
		want   string
	}{
		{"empty method", httpx.Routes{{Path: "/apps", Handler: h}}, "method"},
		{"empty path", httpx.Routes{{Method: http.MethodGet, Handler: h}}, "path"},
		{"missing handler", httpx.Routes{{Method: http.MethodGet, Path: "/apps"}}, "handler"},
		{"relative path", httpx.Routes{{Method: http.MethodGet, Path: "apps", Handler: h}}, "path"},
		{"versioned path", httpx.Routes{{Method: http.MethodGet, Path: "/v1/apps", Handler: h}}, "/v1"},
		{"unknown auth", httpx.Routes{{Method: http.MethodGet, Path: "/apps", Auth: httpx.AuthKind(9), Handler: h}}, "auth"},
		{"duplicate", httpx.Routes{httpx.Get("/apps", h), httpx.Get("/apps", h)}, "duplicate"},
	} {
		err := c.routes.Validate()
		if err == nil {
			t.Errorf("%s: Validate accepted a malformed table", c.name)
			continue
		}
		if !strings.Contains(strings.ToLower(err.Error()), c.want) {
			t.Errorf("%s: Validate error %q does not mention %q", c.name, err, c.want)
		}
	}
	if err := (httpx.Routes{httpx.Get("/apps", h), httpx.Post("/apps", h)}).Validate(); err != nil {
		t.Fatalf("a well-formed table must validate: %v", err)
	}
}

// TestRouteRequestPathIsVersioned states the one prefix rule the composition
// root and the public-path predicate both rely on.
func TestRouteRequestPathIsVersioned(t *testing.T) {
	if got := httpx.Get("/tables/{table_id}/records", nil).RequestPath(); got != "/v1/tables/{table_id}/records" {
		t.Fatalf("RequestPath = %q, want the /v1 prefix", got)
	}
}

// TestRoutesMountAppliesTheBodyKindOfEachEntry locks the request-body
// contract of the route table: Mount installs the media-type check and the
// body cap the entry declares, so a multipart upload route is not refused by
// the JSON gate and a stream route is not capped like a JSON request.
func TestRoutesMountAppliesTheBodyKindOfEachEntry(t *testing.T) {
	// The composition default is a process-wide value set by server.New; pin it
	// so the JSON cap and the per-route upload cap are distinguishable.
	restore := httpx.DefaultBodyLimit()
	httpx.SetDefaultBodyLimit(512)
	defer httpx.SetDefaultBodyLimit(restore)
	seen := ""
	handler := func(w http.ResponseWriter, r *http.Request) {
		seen = r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusOK)
	}
	routes := httpx.Routes{
		httpx.Post("/json", handler),
		httpx.Post("/upload", handler).Multipart(1024),
		httpx.Get("/download", handler).Stream(),
	}
	r := chi.NewRouter()
	r.Route("/v1", func(v1 chi.Router) { routes.Mount(v1) })
	serve := func(method, path, contentType, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	if rec := serve(http.MethodPost, "/v1/json", "application/json", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("JSON route with a JSON body = %d, want 200", rec.Code)
	}
	if rec := serve(http.MethodPost, "/v1/json", "multipart/form-data; boundary=x", "--x--"); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("JSON route with a multipart body = %d, want 415", rec.Code)
	}
	if rec := serve(http.MethodPost, "/v1/upload", "multipart/form-data; boundary=x", "--x--"); rec.Code != http.StatusOK {
		t.Fatalf("multipart route with a multipart body = %d, want 200", rec.Code)
	}
	if rec := serve(http.MethodGet, "/v1/download", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("stream route = %d, want 200", rec.Code)
	}
	if seen != "GET /v1/download" {
		t.Fatalf("handlers saw %q, want the last handler to run", seen)
	}

	// The route cap wins over the composition default, and the JSON route
	// keeps the default it inherits: 700 bytes fits the upload cap (1024) and
	// exceeds the default (512).
	mid := strings.Repeat("a", 700)
	if rec := serve(http.MethodPost, "/v1/upload", "multipart/form-data; boundary=x", mid); rec.Code != http.StatusOK {
		t.Fatalf("upload body under the route cap = %d, want 200", rec.Code)
	}
	if rec := serve(http.MethodPost, "/v1/json", "application/json", mid); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("JSON body over the composition default = %d, want 413", rec.Code)
	}
	if rec := serve(http.MethodPost, "/v1/upload", "multipart/form-data; boundary=x", strings.Repeat("a", 2048)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload body over the route cap = %d, want 413", rec.Code)
	}
}

// TestRoutesValidateRejectsMalformedBodyDeclarations keeps the body columns
// as trustworthy as the rest of the entry.
func TestRoutesValidateRejectsMalformedBodyDeclarations(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) {}
	for _, c := range []struct {
		name   string
		routes httpx.Routes
		want   string
	}{
		{"unknown body kind", httpx.Routes{{Method: http.MethodPost, Path: "/apps", Body: httpx.BodyKind(9), Handler: h}}, "body"},
		{"negative body cap", httpx.Routes{{Method: http.MethodPost, Path: "/apps", MaxBody: -1, Handler: h}}, "body"},
	} {
		err := c.routes.Validate()
		if err == nil {
			t.Errorf("%s: Validate accepted a malformed body declaration", c.name)
			continue
		}
		if !strings.Contains(strings.ToLower(err.Error()), c.want) {
			t.Errorf("%s: Validate error %q does not mention %q", c.name, err, c.want)
		}
	}
}
