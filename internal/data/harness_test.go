package data_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.NewULID()

// switchableAudit forwards to the real sink until a test turns failures on.
type switchableAudit struct {
	mu   sync.Mutex
	sink ports.AuditSink
	fail bool
}

func (s *switchableAudit) Record(ctx context.Context, tx pgx.Tx, ev ports.AuditEvent) error {
	s.mu.Lock()
	failing := s.fail
	s.mu.Unlock()
	if failing {
		return errors.New("audit store unavailable")
	}
	return s.sink.Record(ctx, tx, ev)
}

func (s *switchableAudit) setFail(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = fail
}

type harness struct {
	t      testing.TB
	pool   *pgxpool.Pool
	clock  *clock.Fixed
	ids    *idgen.ULID
	svc    *data.Service
	policy *policy.Service
	config *configsvc.Service
	audit  *audit.Service
	sink   *switchableAudit
	ts     *httptest.Server

	mu    sync.Mutex
	hooks []string
}

// harnessOptions lets a test replace the audit sink or add hooks.
type harnessOptions struct {
	hooks data.Hooks
	audit ports.AuditSink
}

func newHarness(t testing.TB, options ...func(*harnessOptions)) *harness {
	t.Helper()
	pool := testutil.Pool(t)
	clk := &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}
	ids := idgen.NewULID()
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	auditSvc := audit.New(audit.Deps{Pool: pool, Log: log, Clock: clk, IDs: ids})
	checkers := data.NewCheckers(pool)
	policySvc := policy.New(policy.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc, CacheTTL: time.Second,
		Fields: checkers, Resources: checkers,
	})
	cfg := configsvc.New(configsvc.Deps{Pool: pool, Log: log, Clock: clk, Audit: auditSvc})
	h := &harness{t: t, pool: pool, clock: clk, ids: ids, policy: policySvc, config: cfg, audit: auditSvc}
	opts := harnessOptions{
		audit: auditSvc,
		hooks: data.Hooks{
			TableCreated: func(ctx context.Context, tx pgx.Tx, table data.Table, fields []data.Field) error {
				h.recordHook("table.created:" + table.ID)
				return nil
			},
			FieldsReordered: func(ctx context.Context, tx pgx.Tx, table data.Table, fields []data.Field) error {
				h.recordHook("fields.reordered:" + table.ID)
				return nil
			},
		},
	}
	for _, option := range options {
		option(&opts)
	}
	h.sink = &switchableAudit{sink: opts.audit}
	h.svc = data.New(data.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: h.sink,
		Policy: policySvc, Config: cfg, Hooks: opts.hooks,
	})
	h.ts = h.newServer()
	t.Cleanup(h.ts.Close)
	return h
}

// failAudit makes every audit write fail from now on.
func (h *harness) failAudit(fail bool) { h.sink.setFail(fail) }

func (h *harness) recordHook(event string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hooks = append(h.hooks, event)
}

func (h *harness) hookEvents() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.hooks...)
}

func (h *harness) newServer() *httptest.Server {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			ctx := req.Context()
			if v := req.Header.Get("X-Test-Tenant"); v != "" {
				ctx = reqctx.WithTenantID(ctx, v)
			}
			if v := req.Header.Get("X-Test-User"); v != "" {
				ctx = reqctx.WithUserID(ctx, v)
			}
			if v := req.Header.Get("X-Test-Scopes"); v != "" {
				ctx = reqctx.WithScopes(ctx, strings.Split(v, ","))
			}
			if v := req.Header.Get("X-Test-Request"); v != "" {
				ctx = reqctx.WithRequestID(ctx, v)
			}
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	r.Route("/v1", func(v1 chi.Router) {
		v1.Use(idempotency.Middleware(idempotency.NewStore(h.pool)))
		httpx.Mount(v1, h.svc.Routes())
	})
	return httptest.NewServer(r)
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
	return id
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
		httpReq.Header.Set("X-Test-Tenant", req.tenant)
	}
	if req.user != "" {
		httpReq.Header.Set("X-Test-User", req.user)
	}
	if len(req.scopes) > 0 {
		httpReq.Header.Set("X-Test-Scopes", strings.Join(req.scopes, ","))
	}
	httpReq.Header.Set("X-Test-Request", "req-"+testIDs.New())
	for key, value := range req.headers {
		httpReq.Header.Set(key, value)
	}
	res, err := http.DefaultClient.Do(httpReq)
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
