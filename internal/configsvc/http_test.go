package configsvc_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/go-chi/chi/v5"
)

type apiResponse struct {
	status int
	header http.Header
	body   map[string]any
}

func (r apiResponse) code() string {
	envelope, _ := r.body["error"].(map[string]any)
	code, _ := envelope["code"].(string)
	return code
}

func (r apiResponse) details() map[string]any {
	envelope, _ := r.body["error"].(map[string]any)
	details, _ := envelope["details"].(map[string]any)
	return details
}

type apiClient struct {
	t    *testing.T
	base string
}

// newAPIClient points at the stack's assembled server: production middleware
// chain, production route table and the test credential from the X-Test-*
// header constants.
func newAPIClient(t *testing.T, h *harness) *apiClient {
	t.Helper()
	return &apiClient{t: t, base: h.stack.Server.URL}
}

// doAs serves one request through an additional service's own mount with a
// service-level actor. It exists for the construction-time seams app.Build does
// not expose (the usage provider); the handler and error envelope are the
// production ones.
func doAs(t *testing.T, svc *configsvc.Service, method, path string, body any, actor configsvc.Actor) apiResponse {
	t.Helper()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	ctx := reqctx.WithTenantID(req.Context(), actor.TenantID)
	ctx = reqctx.WithUserID(ctx, actor.UserID)
	ctx = reqctx.WithScopes(ctx, actor.Scopes)
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	router.Route("/v1", func(v1 chi.Router) { httpx.Mount(v1, svc.Routes()) })
	router.ServeHTTP(rec, req)
	out := apiResponse{status: rec.Code, header: rec.Header().Clone()}
	if raw := bytes.TrimSpace(rec.Body.Bytes()); len(raw) > 0 {
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			out.body = decoded
		}
	}
	return out
}

func (c *apiClient) do(method, path string, body any, headers map[string]string) apiResponse {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			c.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, c.base+path, reader)
	if err != nil {
		c.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		c.t.Fatalf("read body: %v", err)
	}
	out := apiResponse{status: res.StatusCode, header: res.Header.Clone()}
	if len(bytes.TrimSpace(raw)) > 0 {
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			out.body = decoded
		}
	}
	return out
}

// platformHeaders carry a tenant only because the test auth bridge needs one to
// authenticate; the configuration handlers authorize the platform scope and
// ignore that tenant for global reads and writes.
func platformHeaders() map[string]string {
	return map[string]string{
		testutil.HeaderTenant: "platform", testutil.HeaderUser: "user-platform",
		testutil.HeaderScopes: "platform_admin",
	}
}

func adminHeaders(tenantID string) map[string]string {
	return map[string]string{
		testutil.HeaderTenant: tenantID, testutil.HeaderUser: "user-admin",
		testutil.HeaderScopes: "tenant_admin",
	}
}

func memberHeaders(tenantID string) map[string]string {
	return map[string]string{
		testutil.HeaderTenant: tenantID, testutil.HeaderUser: "user-member",
		testutil.HeaderScopes: "member",
	}
}

func findEntry(t *testing.T, body map[string]any, key string) map[string]any {
	t.Helper()
	items, _ := body["items"].([]any)
	for _, item := range items {
		entry, _ := item.(map[string]any)
		if entry["key"] == key {
			return entry
		}
	}
	t.Fatalf("entry %s missing from response", key)
	return nil
}

// --- configuration endpoints ---

func TestAdminGlobalConfigHTTP(t *testing.T) {
	h := newHarness(t)
	c := newAPIClient(t, h)

	res := c.do(http.MethodGet, "/v1/admin/config", nil, platformHeaders())
	if res.status != http.StatusOK {
		t.Fatalf("GET status = %d body = %v", res.status, res.body)
	}
	items, _ := res.body["items"].([]any)
	if len(items) == 0 {
		t.Fatal("config response is empty")
	}
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item["source"] != configsvc.SourceDefault {
			t.Fatalf("key %v source = %v, want default", item["key"], item["source"])
		}
	}
	entry := findEntry(t, res.body, configsvc.KeyAppCount)
	if entry["value"] != float64(200) || entry["source"] != configsvc.SourceDefault {
		t.Fatalf("default entry = %#v", entry)
	}

	res = c.do(http.MethodGet, "/v1/admin/config", nil, adminHeaders(h.tenant))
	if res.status != http.StatusForbidden || res.code() != "scope.insufficient" {
		t.Fatalf("tenant admin global read = %d %s", res.status, res.code())
	}

	res = c.do(http.MethodPut, "/v1/admin/config", map[string]any{
		"items": []map[string]any{{"key": configsvc.KeyAppCount, "value": 150}},
	}, platformHeaders())
	if res.status != http.StatusOK {
		t.Fatalf("PUT status = %d body = %v", res.status, res.body)
	}
	entry = findEntry(t, res.body, configsvc.KeyAppCount)
	if entry["value"] != float64(150) || entry["source"] != configsvc.SourceGlobal {
		t.Fatalf("written entry = %#v", entry)
	}

	res = c.do(http.MethodPut, "/v1/admin/config", map[string]any{
		"items": []map[string]any{{"key": "bogus.key", "value": 1}},
	}, platformHeaders())
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("invalid write = %d %s", res.status, res.code())
	}
	fields, _ := res.details()["fields"].([]any)
	if len(fields) != 1 {
		t.Fatalf("fields = %#v", res.details())
	}
	first, _ := fields[0].(map[string]any)
	if first["field"] != "bogus.key" {
		t.Fatalf("field diagnostics = %#v", first)
	}

	res = c.do(http.MethodPut, "/v1/admin/config", map[string]any{
		"items": []map[string]any{{"key": configsvc.KeyAppCount, "value": 1}},
	}, adminHeaders(h.tenant))
	if res.status != http.StatusForbidden {
		t.Fatalf("tenant admin global write = %d", res.status)
	}
}

func TestAdminTenantConfigHTTP(t *testing.T) {
	h := newHarness(t)
	other := h.createTenant("other")
	c := newAPIClient(t, h)
	path := "/v1/admin/tenants/" + h.tenant + "/config"

	res := c.do(http.MethodPut, path, map[string]any{
		"items": []map[string]any{{"key": configsvc.KeyAppCount, "value": 12}},
	}, adminHeaders(h.tenant))
	if res.status != http.StatusOK {
		t.Fatalf("tenant PUT = %d body = %v", res.status, res.body)
	}
	entry := findEntry(t, res.body, configsvc.KeyAppCount)
	if entry["value"] != float64(12) || entry["source"] != configsvc.SourceTenantOverride {
		t.Fatalf("override entry = %#v", entry)
	}

	res = c.do(http.MethodGet, path, nil, adminHeaders(h.tenant))
	if res.status != http.StatusOK || findEntry(t, res.body, configsvc.KeyAppCount)["source"] != configsvc.SourceTenantOverride {
		t.Fatalf("tenant GET = %d %v", res.status, res.body)
	}

	res = c.do(http.MethodGet, "/v1/admin/tenants/"+other+"/config", nil, adminHeaders(h.tenant))
	if res.status != http.StatusForbidden || res.code() != "scope.insufficient" {
		t.Fatalf("cross tenant read = %d %s", res.status, res.code())
	}

	res = c.do(http.MethodPut, path, map[string]any{
		"items": []map[string]any{{"key": configsvc.KeyAppCount, "value": 5}},
	}, memberHeaders(h.tenant))
	if res.status != http.StatusForbidden {
		t.Fatalf("member write = %d", res.status)
	}

	res = c.do(http.MethodPut, path, map[string]any{
		"items": []map[string]any{{"key": configsvc.KeyAuditRetentionDays, "value": 90}},
	}, adminHeaders(h.tenant))
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("non-overridable write = %d", res.status)
	}

	res = c.do(http.MethodGet, "/v1/admin/tenants/does-not-exist/config", nil, platformHeaders())
	if res.status != http.StatusNotFound || res.code() != "resource.not_found" {
		t.Fatalf("missing tenant = %d %s", res.status, res.code())
	}
}

func TestAdminConfigVersionsAndRollbackHTTP(t *testing.T) {
	h := newHarness(t)
	c := newAPIClient(t, h)

	if _, err := h.svc.SetGlobal(t.Context(), platformActor(), items(t, map[string]any{configsvc.KeyAppCount: 150})); err != nil {
		t.Fatalf("seed: %v", err)
	}
	first := h.maxVersion(configsvc.ScopeGlobal, "")

	res := c.do(http.MethodGet, "/v1/admin/config/versions?limit=1", nil, platformHeaders())
	if res.status != http.StatusOK {
		t.Fatalf("versions = %d %v", res.status, res.body)
	}
	items, _ := res.body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("versions items = %d", len(items))
	}

	res = c.do(http.MethodGet, "/v1/admin/config/versions", nil, adminHeaders(h.tenant))
	if res.status != http.StatusForbidden {
		t.Fatalf("tenant admin versions = %d", res.status)
	}

	res = c.do(http.MethodPost, "/v1/admin/config:rollback", map[string]any{"version": first}, platformHeaders())
	if res.status != http.StatusOK {
		t.Fatalf("rollback = %d %v", res.status, res.body)
	}
	if findEntry(t, res.body, configsvc.KeyAppCount)["value"] != float64(150) {
		t.Fatalf("rollback body = %v", res.body)
	}

	res = c.do(http.MethodPost, "/v1/admin/config:rollback", map[string]any{"version": 999999}, platformHeaders())
	if res.status != http.StatusNotFound || res.code() != "resource.not_found" {
		t.Fatalf("missing version rollback = %d %s", res.status, res.code())
	}

	res = c.do(http.MethodPost, "/v1/admin/config:rollback", map[string]any{}, platformHeaders())
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("rollback without version = %d", res.status)
	}
}

func TestAdminFeaturesHTTP(t *testing.T) {
	h := newHarness(t)
	c := newAPIClient(t, h)

	res := c.do(http.MethodGet, "/v1/admin/features", nil, adminHeaders(h.tenant))
	if res.status != http.StatusOK {
		t.Fatalf("features = %d %v", res.status, res.body)
	}
	items, _ := res.body["items"].([]any)
	if len(items) != 5 {
		t.Fatalf("features = %d", len(items))
	}

	res = c.do(http.MethodPut, "/v1/admin/features", map[string]any{"feature": "workflow", "enabled": true}, platformHeaders())
	if res.status != http.StatusNoContent {
		t.Fatalf("feature toggle = %d %v", res.status, res.body)
	}
	if !h.svc.Enabled(h.tenant, "workflow") {
		t.Fatal("workflow switch not enabled")
	}

	res = c.do(http.MethodPut, "/v1/admin/features", map[string]any{"feature": "workflow", "enabled": false}, adminHeaders(h.tenant))
	if res.status != http.StatusForbidden {
		t.Fatalf("tenant admin feature toggle = %d", res.status)
	}

	res = c.do(http.MethodPut, "/v1/admin/features", map[string]any{"feature": "nope", "enabled": true}, platformHeaders())
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("unknown feature = %d", res.status)
	}
}

func TestAdminLimitsHTTP(t *testing.T) {
	h := newHarness(t)
	c := newAPIClient(t, h)

	res := c.do(http.MethodGet, "/v1/admin/limits", nil, adminHeaders(h.tenant))
	if res.status != http.StatusOK {
		t.Fatalf("limits = %d %v", res.status, res.body)
	}
	if res.body[configsvc.KeyAppCount] != float64(200) {
		t.Fatalf("default limit = %#v", res.body[configsvc.KeyAppCount])
	}

	res = c.do(http.MethodPut, "/v1/admin/limits", map[string]any{configsvc.KeyTableCount: 7}, adminHeaders(h.tenant))
	if res.status != http.StatusNoContent {
		t.Fatalf("limits write = %d %v", res.status, res.body)
	}
	res = c.do(http.MethodGet, "/v1/admin/limits", nil, adminHeaders(h.tenant))
	if res.body[configsvc.KeyTableCount] != float64(7) {
		t.Fatalf("tenant limit = %#v", res.body[configsvc.KeyTableCount])
	}
	global := c.do(http.MethodGet, "/v1/admin/limits", nil, platformHeaders())
	if global.body[configsvc.KeyTableCount] != float64(50) {
		t.Fatalf("global limit changed by tenant override: %#v", global.body[configsvc.KeyTableCount])
	}

	res = c.do(http.MethodPut, "/v1/admin/limits", map[string]any{"audit.retention_days": 10}, platformHeaders())
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("non limit key = %d %v", res.status, res.body)
	}

	res = c.do(http.MethodPut, "/v1/admin/limits", map[string]any{configsvc.KeyViewCount: 9}, memberHeaders(h.tenant))
	if res.status != http.StatusForbidden {
		t.Fatalf("member limits write = %d", res.status)
	}
}

func TestAdminUsageHTTP(t *testing.T) {
	stack := testutil.NewStack(t)
	fake := fakeUsage{usage: configsvc.Usage{Apps: 4, Tables: 9, Records: 120, CollabConnections: 3}}
	// seam: configsvc 变体实例：注入 fake Usage 验证用量返回
	svc := configsvc.New(configsvc.Deps{Pool: stack.Pool, Log: testLogger(), Usage: fake})
	t.Cleanup(svc.Close)
	tenant := createTenantRow(t, stack.Pool, "acme")
	other := createTenantRow(t, stack.Pool, "other")

	res := doAs(t, svc, http.MethodGet, "/v1/admin/usage", nil, tenantAdminActor(tenant))
	if res.status != http.StatusOK {
		t.Fatalf("usage = %d %v", res.status, res.body)
	}
	if res.body["apps"] != float64(4) || res.body["tables"] != float64(9) || res.body["records"] != float64(120) || res.body["collab_connections"] != float64(3) {
		t.Fatalf("usage body = %v", res.body)
	}

	res = doAs(t, svc, http.MethodGet, "/v1/admin/usage?tenant_id="+other, nil, tenantAdminActor(tenant))
	if res.status != http.StatusForbidden {
		t.Fatalf("cross tenant usage = %d", res.status)
	}
	res = doAs(t, svc, http.MethodGet, "/v1/admin/usage?tenant_id="+other, nil, platformActor())
	if res.status != http.StatusOK {
		t.Fatalf("platform usage for tenant = %d %v", res.status, res.body)
	}
}

func TestTenantPatchLimitsMapping(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()

	entries, err := h.svc.SetTenantLimits(ctx, tenantAdminActor(h.tenant), h.tenant, map[string]int{
		configsvc.KeyAppCount:   5,
		configsvc.KeyTableCount: 6,
	})
	if err != nil {
		t.Fatalf("set tenant limits: %v", err)
	}
	byKey := index(entries)
	assertEntry(t, byKey, configsvc.KeyAppCount, int64(5), configsvc.SourceTenantOverride)
	assertEntry(t, byKey, configsvc.KeyTableCount, int64(6), configsvc.SourceTenantOverride)

	if _, err := h.svc.SetTenantLimits(ctx, tenantAdminActor(h.tenant), h.tenant, map[string]int{"collab.message_bytes": 1}); err == nil {
		t.Fatal("non limit key accepted by the limits mapping")
	}
}

// Concurrent admin PUTs against one tenant are serialized by the database lock:
// no batch is half applied and every success gets a strictly higher version.
func TestConcurrentAdminPutHTTP(t *testing.T) {
	h := newHarness(t)
	c := newAPIClient(t, h)
	path := "/v1/admin/tenants/" + h.tenant + "/config"

	const writers = 6
	var wg sync.WaitGroup
	statuses := make(chan int, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res := c.do(http.MethodPut, path, map[string]any{
				"items": []map[string]any{
					{"key": configsvc.KeyAppCount, "value": 10 + idx},
					{"key": configsvc.KeyTableCount, "value": 10 + idx},
					{"key": configsvc.KeyViewCount, "value": 10 + idx},
				},
			}, adminHeaders(h.tenant))
			statuses <- res.status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != http.StatusOK {
			t.Fatalf("concurrent PUT status = %d", status)
		}
	}
	snap := h.svc.Snapshot(h.tenant)
	app, table, views := snap.Int(configsvc.KeyAppCount), snap.Int(configsvc.KeyTableCount), snap.Int(configsvc.KeyViewCount)
	if app != table || table != views {
		t.Fatalf("half-applied HTTP batch: app=%d table=%d views=%d", app, table, views)
	}
	if got := h.countVersions(configsvc.ScopeTenant, h.tenant); got != writers {
		t.Fatalf("versions = %d, want %d", got, writers)
	}
}
