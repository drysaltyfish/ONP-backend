package data_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.Or(nil)

// harness is a thin adapter over testutil.Stack: the Stack owns the database,
// the assembled service graph and the server, including the production view
// hooks. Only the data-model fixtures and assertions live here.
type harness struct {
	t      testing.TB
	pool   *pgxpool.Pool
	clock  *clock.Fixed
	svc    *data.Service
	policy *policy.Service
	config *configsvc.Service
	ts     *httptest.Server

	// hooks is the installed production hook set with the observation wrappers
	// applied; a test may copy it, change one member and set it again.
	hooks data.Hooks

	mu     sync.Mutex
	events []string
}

func newHarness(t testing.TB) *harness { return newHarnessWith(t, testutil.StackOptions{}) }

// newHarnessWithLog is the same stack with a log sink the test can read. The
// logger is a construct-time seam of the shared Stack (app.Build hands one
// logger to every slice), so a test that asserts on production log records does
// not rebuild a slice on its own — data_test keeps zero constructor sites.
func newHarnessWithLog(t testing.TB, log *slog.Logger) *harness {
	return newHarnessWith(t, testutil.StackOptions{Log: log})
}

func newHarnessWith(t testing.TB, options testutil.StackOptions) *harness {
	t.Helper()
	clk := &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}
	options.Clock = clk
	stack := testutil.NewStackWith(t, options)
	h := &harness{
		t: t, pool: stack.Pool, clock: clk,
		svc: stack.Runtime.Data, policy: stack.Runtime.Policy,
		config: stack.Runtime.Config, ts: stack.Server,
	}
	hooks := stack.Runtime.Views.Hooks()
	created, reordered := hooks.TableCreated, hooks.FieldsReordered
	hooks.TableCreated = func(ctx context.Context, tx pgx.Tx, table data.Table, fields []data.Field) error {
		h.recordHook("table.created:" + table.ID)
		if created == nil {
			return nil
		}
		return created(ctx, tx, table, fields)
	}
	hooks.FieldsReordered = func(ctx context.Context, tx pgx.Tx, table data.Table, fields []data.Field) error {
		h.recordHook("fields.reordered:" + table.ID)
		if reordered == nil {
			return nil
		}
		return reordered(ctx, tx, table, fields)
	}
	h.hooks = hooks
	h.svc.SetHooks(hooks)
	return h
}

// failAudit makes every audit write fail (and then succeeds again) by hiding
// the append-only table: the production failure mode the audit slice uses.
func (h *harness) failAudit(fail bool) {
	h.t.Helper()
	var err error
	if fail {
		_, err = h.pool.Exec(context.Background(), "ALTER TABLE audit_logs RENAME TO audit_logs_failed")
	} else {
		_, err = h.pool.Exec(context.Background(), "ALTER TABLE audit_logs_failed RENAME TO audit_logs")
	}
	if err != nil {
		h.t.Fatalf("toggle audit failure: %v", err)
	}
}

// setValidateField adds a field validator on top of the production hooks. The
// stored definition is passed through as current so a hook can tell an update
// from a creation.
func (h *harness) setValidateField(fn func(context.Context, pgx.Tx, data.Table, *data.Field, data.FieldInput) error) {
	h.t.Helper()
	hooks := h.hooks
	hooks.ValidateField = fn
	h.svc.SetHooks(hooks)
}

func (h *harness) recordHook(event string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, event)
}

func (h *harness) hookEvents() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.events...)
}

// --- fixtures ---

func (h *harness) tenant(name string) string {
	h.t.Helper()
	id := testIDs.New()
	now := h.clock.Now()
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO tenants (id, name, status, created_at, updated_at) VALUES ($1,$2,'active',$3,$3)",
		id, name, now); err != nil {
		h.t.Fatalf("create tenant %s: %v", name, err)
	}
	// The stack serves the production middleware chain, rate limiting included.
	// Tests issue their requests back to back, so the tenant gets a ceiling far
	// above anything a fixture needs; every other limit stays at its default.
	h.raiseRateLimits(id)
	return id
}

// raiseGlobalLimits lifts the platform value of the given limit keys. A tenant
// override may only lower the global value, so a fixture that needs a high
// tenant value raises the global ceiling first (ticket 16).
func (h *harness) raiseGlobalLimits(t testing.TB, limits map[string]int) {
	t.Helper()
	items := make([]configsvc.Item, 0, len(limits))
	for key, value := range limits {
		items = append(items, configsvc.Item{Key: key, Value: []byte(strconv.Itoa(value))})
	}
	platform := configsvc.Actor{UserID: testIDs.New(), Scopes: []string{"platform_admin"}}
	if _, err := h.config.SetGlobal(context.Background(), platform, items); err != nil {
		t.Fatalf("raise global limits: %v", err)
	}
}

// raiseRateLimits lifts only the request-rate limits of a fixture tenant.
func (h *harness) raiseRateLimits(tenantID string) {
	h.t.Helper()
	h.raiseGlobalLimits(h.t, map[string]int{
		configsvc.KeyRateTenant: 100_000,
		configsvc.KeyRateUser:   100_000,
	})
	actor := configsvc.Actor{UserID: testIDs.New(), TenantID: tenantID, Scopes: []string{"tenant_admin"}}
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	if _, err := h.config.SetTenantLimits(ctx, actor, tenantID, map[string]int{
		configsvc.KeyRateTenant: 100_000,
		configsvc.KeyRateUser:   100_000,
	}); err != nil {
		h.t.Fatalf("raise rate limits: %v", err)
	}
}

func (h *harness) user(tenantID, username string, scopes ...string) string {
	h.t.Helper()
	id := testIDs.New()
	now := h.clock.Now()
	if scopes == nil {
		scopes = []string{}
	}
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO users (id, tenant_id, username, email, status, password_hash, scopes, auth_epoch, created_at, updated_at) "+
			"VALUES ($1,$2,$3,$4,'active','x',$5,0,$6,$6)",
		id, tenantID, username, username+"@example.test", scopes, now); err != nil {
		h.t.Fatalf("create user %s: %v", username, err)
	}
	return id
}

func (h *harness) group(tenantID, name string) string {
	h.t.Helper()
	id := testIDs.New()
	if _, err := h.pool.Exec(context.Background(), "INSERT INTO groups (id, tenant_id, name, created_at) VALUES ($1,$2,$3,$4)",
		id, tenantID, name, h.clock.Now()); err != nil {
		h.t.Fatalf("create group: %v", err)
	}
	return id
}

func (h *harness) join(groupID, userID, tenantID string) {
	h.t.Helper()
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO group_members (group_id, user_id, tenant_id, joined_at) VALUES ($1,$2,$3,$4)",
		groupID, userID, tenantID, h.clock.Now()); err != nil {
		h.t.Fatalf("join group: %v", err)
	}
}

// record inserts one record whose data is the given JSON object.
func (h *harness) record(tableID, tenantID, dataJSON string) string {
	h.t.Helper()
	id := testIDs.New()
	now := h.clock.Now()
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO records (id, tenant_id, table_id, data, version, created_at, updated_at) VALUES ($1,$2,$3,$4::jsonb,1,$5,$5)",
		id, tenantID, tableID, dataJSON, now); err != nil {
		h.t.Fatalf("insert record: %v", err)
	}
	return id
}

func (h *harness) recordData(t testing.TB, recordID string) map[string]any {
	t.Helper()
	var raw []byte
	if err := h.pool.QueryRow(context.Background(), "SELECT data FROM records WHERE id=$1", recordID).Scan(&raw); err != nil {
		t.Fatalf("read record %s: %v", recordID, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode record data: %v", err)
	}
	return decoded
}

func (h *harness) countRows(t testing.TB, query string, args ...any) int {
	t.Helper()
	var total int
	if err := h.pool.QueryRow(context.Background(), query, args...).Scan(&total); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return total
}

func (h *harness) auditCount(t testing.TB, action string) int {
	t.Helper()
	return h.countRows(t, "SELECT count(*) FROM audit_logs WHERE action=$1", action)
}

func (h *harness) indexExists(t testing.TB, name string) bool {
	t.Helper()
	var exists bool
	if err := h.pool.QueryRow(context.Background(),
		"SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1)", name).Scan(&exists); err != nil {
		t.Fatalf("index lookup: %v", err)
	}
	return exists
}

// --- HTTP helpers ---

type apiResponse struct {
	status int
	header http.Header
	body   map[string]any
	raw    []byte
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

func (r apiResponse) str(key string) string {
	value, _ := r.body[key].(string)
	return value
}

func (r apiResponse) number(key string) int {
	value, _ := r.body[key].(float64)
	return int(value)
}

func (r apiResponse) items() []map[string]any {
	raw, _ := r.body["items"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

type request struct {
	method  string
	path    string
	body    any
	tenant  string
	user    string
	scopes  []string
	headers map[string]string
}

func (h *harness) do(req request) apiResponse {
	h.t.Helper()
	var reader io.Reader
	if req.body != nil {
		payload, err := json.Marshal(req.body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	httpReq, err := http.NewRequest(req.method, h.ts.URL+req.path, reader)
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	if req.body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if req.tenant != "" {
		httpReq.Header.Set(testutil.HeaderTenant, req.tenant)
	}
	if req.user != "" {
		httpReq.Header.Set(testutil.HeaderUser, req.user)
	}
	if len(req.scopes) > 0 {
		httpReq.Header.Set(testutil.HeaderScopes, strings.Join(req.scopes, ","))
	}
	httpReq.Header.Set(testutil.HeaderRequest, "req-"+testIDs.New())
	for key, value := range req.headers {
		httpReq.Header.Set(key, value)
	}
	res, err := h.ts.Client().Do(httpReq)
	if err != nil {
		h.t.Fatalf("%s %s: %v", req.method, req.path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		h.t.Fatalf("read body: %v", err)
	}
	out := apiResponse{status: res.StatusCode, header: res.Header.Clone(), raw: raw}
	if len(bytes.TrimSpace(raw)) > 0 {
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			out.body = decoded
		}
	}
	return out
}

func (h *harness) get(path, tenant, user string, scopes ...string) apiResponse {
	return h.do(request{method: http.MethodGet, path: path, tenant: tenant, user: user, scopes: scopes})
}

func (h *harness) post(path string, body any, tenant, user string, scopes ...string) apiResponse {
	return h.do(request{method: http.MethodPost, path: path, body: body, tenant: tenant, user: user, scopes: scopes})
}

func (h *harness) patch(path string, body any, tenant, user string, scopes ...string) apiResponse {
	return h.do(request{method: http.MethodPatch, path: path, body: body, tenant: tenant, user: user, scopes: scopes})
}

func (h *harness) delete(path, tenant, user string, scopes ...string) apiResponse {
	return h.do(request{method: http.MethodDelete, path: path, tenant: tenant, user: user, scopes: scopes})
}

// --- composition helpers ---

// createApp creates an app through the API and returns the app id.
func (h *harness) createApp(tenantID, userID, name string) string {
	h.t.Helper()
	res := h.post("/v1/apps", map[string]any{"name": name}, tenantID, userID)
	if res.status != http.StatusCreated {
		h.t.Fatalf("create app %q: status %d body %s", name, res.status, res.raw)
	}
	return res.str("id")
}

// appTree creates an app and returns the app, its default table and fields.
func (h *harness) appTree(tenantID, userID, name string) (string, string, []map[string]any) {
	h.t.Helper()
	appID := h.createApp(tenantID, userID, name)
	tables := h.get("/v1/apps/"+appID+"/tables", tenantID, userID)
	if tables.status != http.StatusOK {
		h.t.Fatalf("list tables: %d %s", tables.status, tables.raw)
	}
	items := tables.items()
	if len(items) != 1 {
		h.t.Fatalf("default tables = %d, want 1", len(items))
	}
	tableID, _ := items[0]["id"].(string)
	fields := h.get("/v1/tables/"+tableID+"/fields", tenantID, userID)
	if fields.status != http.StatusOK {
		h.t.Fatalf("list fields: %d %s", fields.status, fields.raw)
	}
	return appID, tableID, fields.items()
}

// createTable creates a table and returns its id.
func (h *harness) createTable(appID, tenantID, userID, name string, fields []map[string]any) apiResponse {
	h.t.Helper()
	body := map[string]any{"name": name}
	if fields != nil {
		body["fields"] = fields
	}
	return h.post("/v1/apps/"+appID+"/tables", body, tenantID, userID)
}

// createField creates a field and returns the response.
func (h *harness) createField(tableID, tenantID, userID string, body map[string]any) apiResponse {
	h.t.Helper()
	return h.post("/v1/tables/"+tableID+"/fields", body, tenantID, userID)
}

// bindRole binds a system role of the app to a user or group.
func (h *harness) bindRole(t testing.TB, tenantID, appID, ownerID, roleName string, principalType policy.PrincipalType, principalID string) {
	t.Helper()
	ctx := h.as(tenantID, ownerID)
	roles, err := h.policy.ListRoles(ctx, appID)
	if err != nil {
		t.Fatalf("list roles: %v", err)
	}
	for _, role := range roles {
		if role.Name != roleName {
			continue
		}
		_, err := h.policy.CreateBinding(ctx, appID, policy.RoleBinding{
			RoleID: role.ID, PrincipalType: principalType, PrincipalID: principalID,
			ResourceType: policy.BindApp, ResourceID: appID,
		})
		if err != nil {
			t.Fatalf("bind role %s: %v", roleName, err)
		}
		return
	}
	t.Fatalf("role %s not found", roleName)
}

func (h *harness) as(tenantID, userID string, scopes ...string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, userID)
	ctx = reqctx.WithRequestID(ctx, "req-"+testIDs.New())
	if len(scopes) > 0 {
		ctx = reqctx.WithScopes(ctx, scopes)
	}
	return ctx
}

// setTenantLimits updates tenant limit overrides.
func (h *harness) setTenantLimits(t testing.TB, tenantID string, limits map[string]int) {
	t.Helper()
	actor := configsvc.Actor{UserID: testIDs.New(), TenantID: tenantID, Scopes: []string{"tenant_admin"}}
	if _, err := h.config.SetTenantLimits(h.as(tenantID, actor.UserID, "tenant_admin"), actor, tenantID, limits); err != nil {
		t.Fatalf("set tenant limits: %v", err)
	}
}

// setAppCreatePolicy updates the app.create_policy override of a tenant.
func (h *harness) setAppCreatePolicy(t testing.TB, tenantID, value string) {
	t.Helper()
	actor := configsvc.Actor{UserID: testIDs.New(), TenantID: tenantID, Scopes: []string{"tenant_admin"}}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal policy: %v", err)
	}
	if _, err := h.config.SetTenant(h.as(tenantID, actor.UserID, "tenant_admin"), actor, tenantID,
		[]configsvc.Item{{Key: configsvc.KeyAppCreatePolicy, Value: raw}}); err != nil {
		t.Fatalf("set app.create_policy: %v", err)
	}
}

// advance moves the fixed clock forward.
func (h *harness) advance(d time.Duration) { h.clock.Set(h.clock.Now().Add(d)) }
