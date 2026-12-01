package query_test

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
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.Or(nil)

// harness is a thin adapter over testutil.Stack: the Stack owns the database,
// the assembled service graph (with the production logger) and the server.
// Only the query fixtures and assertions live here.
type harness struct {
	t       testing.TB
	pool    *pgxpool.Pool
	clock   *clock.Fixed
	data    *data.Service
	policy  *policy.Service
	records *records.Service
	query   *query.Service
	config  *configsvc.Service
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
	clk := &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	stack := testutil.NewStackWith(t, testutil.StackOptions{Clock: clk, Log: log})
	return &harness{
		t: t, pool: stack.Pool, clock: clk,
		data: stack.Runtime.Data, policy: stack.Runtime.Policy,
		records: stack.Runtime.Records, query: stack.Runtime.Query,
		config: stack.Runtime.Config, logs: logs, ts: stack.Server,
	}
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
		httpReq.Header.Set(testutil.HeaderTenant, req.tenant)
	}
	if req.user != "" {
		httpReq.Header.Set(testutil.HeaderUser, req.user)
	}
	res, err := h.ts.Client().Do(httpReq)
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
