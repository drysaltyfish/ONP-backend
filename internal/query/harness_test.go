package query_test

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.NewULID()

// cursorSecret is the fixed HMAC key of the tests.
var cursorSecret = []byte("0123456789abcdef0123456789abcdef")

type harness struct {
	t       testing.TB
	pool    *pgxpool.Pool
	clock   *clock.Fixed
	ids     *idgen.ULID
	data    *data.Service
	policy  *policy.Service
	records *records.Service
	query   *query.Service
	config  *configsvc.Service
	audit   *audit.Service
	logs    *syncBuffer
	ts      *httptest.Server
}

// syncBuffer keeps the structured log lines of one test so a test can assert on
// a degradation warning.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newHarness(t testing.TB) *harness {
	t.Helper()
	pool := testutil.Pool(t)
	clk := &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}
	ids := idgen.NewULID()
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	auditSvc := audit.New(audit.Deps{Pool: pool, Log: log, Clock: clk, IDs: ids})
	checkers := data.NewCheckers(pool)
	policySvc := policy.New(policy.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc, CacheTTL: time.Second,
		Fields: checkers, Resources: checkers,
	})
	cfg := configsvc.New(configsvc.Deps{Pool: pool, Log: log, Clock: clk, Audit: auditSvc})
	h := &harness{t: t, pool: pool, clock: clk, ids: ids, policy: policySvc, config: cfg, audit: auditSvc, logs: logs}
	h.data = data.New(data.Deps{Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc, Policy: policySvc, Config: cfg})
	h.records = records.New(records.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc, Policy: policySvc, Config: cfg, Tables: h.data,
	})
	svc, err := query.New(query.Deps{
		Pool: pool, Log: log, Config: cfg.Limits(), Records: h.records,
		CursorSecret: cursorSecret,
	})
	if err != nil {
		t.Fatalf("build query service: %v", err)
	}
	h.query = svc
	h.ts = h.newServer()
	t.Cleanup(h.ts.Close)
	return h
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
			if v := req.Header.Get("X-Test-Request"); v != "" {
				ctx = reqctx.WithRequestID(ctx, v)
			}
			next.ServeHTTP(w, req.WithContext(ctx))
		})
	})
	r.Route("/v1", func(v1 chi.Router) {
		httpx.Mount(v1, h.data.Routes())
		httpx.Mount(v1, h.records.Routes())
		httpx.Mount(v1, h.query.Routes())
	})
	return httptest.NewServer(r)
}

// ctx builds a service-level context for one tenant and user.
func (h *harness) ctx(tenantID, userID string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, userID)
	return reqctx.WithRequestID(ctx, "req-"+testIDs.New())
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
		id, tenantID, username, username+"-"+id+"@example.test", scopes, now); err != nil {
		h.t.Fatalf("create user %s: %v", username, err)
	}
	return id
}

// newApp creates an application and returns its default table.
func (h *harness) newApp(tenantID, userID, name string) (string, string) {
	h.t.Helper()
	app, err := h.data.CreateApp(h.ctx(tenantID, userID), data.AppInput{Name: name})
	if err != nil {
		h.t.Fatalf("create app %q: %v", name, err)
	}
	tables, err := h.data.ListTables(h.ctx(tenantID, userID), app.ID)
	if err != nil {
		h.t.Fatalf("list tables: %v", err)
	}
	if len(tables) != 1 {
		h.t.Fatalf("expected one default table, got %d", len(tables))
	}
	return app.ID, tables[0].ID
}

func (h *harness) addField(tenantID, userID, tableID string, in data.FieldInput) data.Field {
	h.t.Helper()
	field, err := h.data.CreateField(h.ctx(tenantID, userID), tableID, in)
	if err != nil {
		h.t.Fatalf("create field %q: %v", in.Name, err)
	}
	return field
}

// primaryField returns the index column of a fresh table.
func (h *harness) primaryField(tenantID, userID, tableID string) data.Field {
	h.t.Helper()
	fields, err := h.data.ListFields(h.ctx(tenantID, userID), tableID)
	if err != nil {
		h.t.Fatalf("list fields: %v", err)
	}
	for _, field := range fields {
		if field.IsPrimary {
			return field
		}
	}
	h.t.Fatalf("table %s has no primary field", tableID)
	return data.Field{}
}

// scopedRole binds a custom role to one user on one table.
func (h *harness) scopedRole(tenantID, adminID, appID, tableID, userID string, permissions map[string][]string, predicate map[string]any, fieldPerms map[string]any) policy.Role {
	h.t.Helper()
	ctx := h.ctx(tenantID, adminID)
	in := policy.RoleInput{Name: "scoped-" + testIDs.New()[:8], Permissions: permissions}
	if predicate != nil {
		raw, err := json.Marshal(predicate)
		if err != nil {
			h.t.Fatalf("marshal predicate: %v", err)
		}
		in.RowPredicate = raw
	}
	if fieldPerms != nil {
		raw, err := json.Marshal(fieldPerms)
		if err != nil {
			h.t.Fatalf("marshal field perms: %v", err)
		}
		in.FieldPerms = raw
	}
	role, err := h.policy.CreateRole(ctx, appID, in)
	if err != nil {
		h.t.Fatalf("create role: %v", err)
	}
	if _, err := h.policy.CreateBinding(ctx, appID, policy.RoleBinding{
		RoleID: role.ID, PrincipalType: policy.PrincipalUser, PrincipalID: userID,
		ResourceType: policy.BindTable, ResourceID: tableID,
	}); err != nil {
		h.t.Fatalf("create binding: %v", err)
	}
	return role
}

// setPageLimit lowers limit.page_size for one tenant.
func (h *harness) setPageLimit(tenantID string, value int) {
	h.t.Helper()
	actor := configsvc.Actor{UserID: testIDs.New(), TenantID: tenantID, Scopes: []string{"tenant_admin"}}
	if _, err := h.config.SetTenantLimits(h.ctx(tenantID, actor.UserID), actor, tenantID,
		map[string]int{configsvc.KeyPageSize: value}); err != nil {
		h.t.Fatalf("set page limit: %v", err)
	}
}

// tableSeq reads the stored sequence of a table.
func (h *harness) tableSeq(tableID string) int64 {
	h.t.Helper()
	var seq int64
	if err := h.pool.QueryRow(context.Background(), "SELECT seq FROM tables WHERE id=$1", tableID).Scan(&seq); err != nil {
		h.t.Fatalf("read table seq: %v", err)
	}
	return seq
}

func (h *harness) operationCount(tableID string) int {
	h.t.Helper()
	var total int
	if err := h.pool.QueryRow(context.Background(), "SELECT count(*) FROM operations WHERE table_id=$1", tableID).Scan(&total); err != nil {
		h.t.Fatalf("count operations: %v", err)
	}
	return total
}

// --- HTTP helpers ---

type apiResponse struct {
	status int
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

func (r apiResponse) items() []any {
	value, _ := r.body["items"].([]any)
	return value
}

func (r apiResponse) item(i int) map[string]any {
	items := r.items()
	if i >= len(items) {
		return map[string]any{}
	}
	value, _ := items[i].(map[string]any)
	return value
}

type request struct {
	method string
	path   string
	body   any
	tenant string
	user   string
}

func (h *harness) send(req request) (apiResponse, error) {
	var reader io.Reader
	if req.body != nil {
		payload, err := json.Marshal(req.body)
		if err != nil {
			return apiResponse{}, err
		}
		reader = bytes.NewReader(payload)
	}
	httpReq, err := http.NewRequest(req.method, h.ts.URL+req.path, reader)
	if err != nil {
		return apiResponse{}, err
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
	res, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return apiResponse{}, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return apiResponse{}, err
	}
	out := apiResponse{status: res.StatusCode, raw: raw}
	if len(bytes.TrimSpace(raw)) > 0 {
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			out.body = decoded
		}
	}
	return out, nil
}

func (h *harness) do(req request) apiResponse {
	h.t.Helper()
	res, err := h.send(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", req.method, req.path, err)
	}
	return res
}

func (h *harness) get(path, tenant, user string) apiResponse {
	return h.do(request{method: http.MethodGet, path: path, tenant: tenant, user: user})
}

func (h *harness) queryRecords(tableID, tenant, user string, body map[string]any) apiResponse {
	return h.do(request{method: http.MethodPost, path: "/v1/tables/" + tableID + "/records:query", body: body, tenant: tenant, user: user})
}

// createRecord creates one record through the write API.
func (h *harness) createRecord(tableID, tenant, user string, cellData map[string]any) apiResponse {
	h.t.Helper()
	return h.do(request{method: http.MethodPost, path: "/v1/tables/" + tableID + "/records",
		body: map[string]any{"data": cellData}, tenant: tenant, user: user})
}

func (h *harness) mustCreate(tableID, tenant, user string, cellData map[string]any) map[string]any {
	h.t.Helper()
	res := h.createRecord(tableID, tenant, user, cellData)
	if res.status != http.StatusCreated {
		h.t.Fatalf("create record: %d %s", res.status, res.raw)
	}
	return res.body
}

// ids extracts the record ids of a page in order.
func recordIDs(res apiResponse) []string {
	out := make([]string, 0, len(res.items()))
	for _, item := range res.items() {
		record, _ := item.(map[string]any)
		id, _ := record["id"].(string)
		out = append(out, id)
	}
	return out
}

func hasID(ids []string, want string) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

func dataOf(record map[string]any) map[string]any {
	data, _ := record["data"].(map[string]any)
	return data
}

func stringsOf(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		text, _ := item.(string)
		out = append(out, text)
	}
	return out
}

var _ = strings.TrimSpace
