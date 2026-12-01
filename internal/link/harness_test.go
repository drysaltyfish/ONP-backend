package link_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestMain installs link in the process registry exactly like root composition
// does, before any service is built.
func TestMain(m *testing.M) {
	if err := link.Install(); err != nil {
		fmt.Fprintln(os.Stderr, "install link field type:", err)
		os.Exit(1)
	}
	testutil.Main(m)
}

var testIDs = idgen.NewULID()

// cursorSecret is the fixed HMAC key of the test queries.
var cursorSecret = []byte("0123456789abcdef0123456789abcdef")

// countingQuerier counts the statements the read summary issues, so a test can
// prove the summary is grouped instead of issued per record.
type countingQuerier struct {
	q db.Querier

	mu    sync.Mutex
	count int
	sql   []string
}

func newCountingQuerier(q db.Querier) *countingQuerier { return &countingQuerier{q: q} }

func (c *countingQuerier) record(sql string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.count++
	c.sql = append(c.sql, sql)
}

func (c *countingQuerier) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.record(sql)
	return c.q.Exec(ctx, sql, args...)
}

func (c *countingQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.record(sql)
	return c.q.Query(ctx, sql, args...)
}

func (c *countingQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.record(sql)
	return c.q.QueryRow(ctx, sql, args...)
}

func (c *countingQuerier) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.count = 0
	c.sql = nil
}

func (c *countingQuerier) statements() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.sql...)
}

// harness composes the slices the way root will: link installed in the field type
// registry, the data hook installed through SetHooks, the write validator through
// SetFieldValidator and the read summary through query.Deps.Decorator.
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
	counter *countingQuerier
	ts      *httptest.Server
}

func newHarness(t testing.TB) *harness {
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
	h := &harness{
		t: t, pool: pool, clock: clk, ids: ids, policy: policySvc, config: cfg, audit: auditSvc,
		counter: newCountingQuerier(pool),
	}
	h.data = data.New(data.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc, Policy: policySvc, Config: cfg,
	})
	h.records = records.New(records.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc, Policy: policySvc, Config: cfg,
		Tables: h.data,
	})
	// Exactly the wiring root performs (documented in docs/records.md).
	h.records.SetFieldValidator(link.NewValueValidator(link.Deps{
		Registry: fieldtype.Default(), Targets: h.records,
	}))
	h.data.SetHooks(link.NewFieldValidator().Hooks())
	svc, err := query.New(query.Deps{
		Pool: pool, Log: log, Config: cfg.Limits(), Records: h.records, CursorSecret: cursorSecret,
		Decorator: link.NewDecorator(link.Deps{
			Registry: fieldtype.Default(), Targets: h.records, Querier: h.counter,
		}),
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

// newApp creates an application and returns it with its default table.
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

// createTable adds one more table to an application.
func (h *harness) createTable(tenantID, userID, appID, name string) string {
	h.t.Helper()
	table, err := h.data.CreateTable(h.ctx(tenantID, userID), appID, data.TableInput{Name: name})
	if err != nil {
		h.t.Fatalf("create table %q: %v", name, err)
	}
	return table.ID
}

func (h *harness) addField(tenantID, userID, tableID string, in data.FieldInput) data.Field {
	h.t.Helper()
	field, err := h.data.CreateField(h.ctx(tenantID, userID), tableID, in)
	if err != nil {
		h.t.Fatalf("create field %q: %v", in.Name, err)
	}
	return field
}

func (h *harness) tryAddField(tenantID, userID, tableID string, in data.FieldInput) (data.Field, error) {
	h.t.Helper()
	return h.data.CreateField(h.ctx(tenantID, userID), tableID, in)
}

// addLinkField creates a link field pointing at targetTableID.
func (h *harness) addLinkField(tenantID, userID, tableID, name, targetTableID string) data.Field {
	h.t.Helper()
	return h.addField(tenantID, userID, tableID, data.FieldInput{
		Name: name, Type: fieldtype.Link,
		Property: map[string]any{link.PropertyTargetTableID: targetTableID},
	})
}

func (h *harness) fields(tenantID, userID, tableID string) []data.Field {
	h.t.Helper()
	fields, err := h.data.ListFields(h.ctx(tenantID, userID), tableID)
	if err != nil {
		h.t.Fatalf("list fields: %v", err)
	}
	return fields
}

func (h *harness) fieldNamed(tenantID, userID, tableID, name string) data.Field {
	h.t.Helper()
	for _, field := range h.fields(tenantID, userID, tableID) {
		if field.Name == name {
			return field
		}
	}
	h.t.Fatalf("field %q not found in table %s", name, tableID)
	return data.Field{}
}

func (h *harness) primaryField(tenantID, userID, tableID string) data.Field {
	h.t.Helper()
	for _, field := range h.fields(tenantID, userID, tableID) {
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
	// The tail of the ULID is the entropy part: the leading characters are a
	// timestamp and collide for roles created within the same millisecond.
	in := policy.RoleInput{Name: "scoped-" + testIDs.New()[17:], Permissions: permissions}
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

// --- database assertions ---

func (h *harness) countRows(query string, args ...any) int {
	h.t.Helper()
	var total int
	if err := h.pool.QueryRow(context.Background(), query, args...).Scan(&total); err != nil {
		h.t.Fatalf("count %q: %v", query, err)
	}
	return total
}

func (h *harness) recordData(recordID string) map[string]any {
	h.t.Helper()
	var raw []byte
	if err := h.pool.QueryRow(context.Background(), "SELECT data FROM records WHERE id=$1", recordID).Scan(&raw); err != nil {
		h.t.Fatalf("read record %s: %v", recordID, err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		h.t.Fatalf("decode record data: %v", err)
	}
	return decoded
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

func (r apiResponse) fields() []any {
	fields, _ := r.details()["fields"].([]any)
	return fields
}

func (r apiResponse) items() []any {
	value, _ := r.body["items"].([]any)
	return value
}

func (r apiResponse) item(index int) map[string]any {
	items := r.items()
	if index >= len(items) {
		return map[string]any{}
	}
	value, _ := items[index].(map[string]any)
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
	httpReq.Header.Set("X-Test-Request", "req-"+testIDs.New())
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

func (h *harness) post(path string, body any, tenant, user string) apiResponse {
	return h.do(request{method: http.MethodPost, path: path, body: body, tenant: tenant, user: user})
}

func (h *harness) patch(path string, body any, tenant, user string) apiResponse {
	return h.do(request{method: http.MethodPatch, path: path, body: body, tenant: tenant, user: user})
}

func (h *harness) delete(path, tenant, user string) apiResponse {
	return h.do(request{method: http.MethodDelete, path: path, tenant: tenant, user: user})
}

func (h *harness) createRecord(tableID, tenant, user string, cellData map[string]any) apiResponse {
	h.t.Helper()
	return h.post("/v1/tables/"+tableID+"/records", map[string]any{"data": cellData}, tenant, user)
}

func (h *harness) mustCreate(tableID, tenant, user string, cellData map[string]any) map[string]any {
	h.t.Helper()
	res := h.createRecord(tableID, tenant, user, cellData)
	if res.status != http.StatusCreated {
		h.t.Fatalf("create record: %d %s", res.status, res.raw)
	}
	return res.body
}

func (h *harness) listRecords(tableID, tenant, user string) apiResponse {
	h.t.Helper()
	return h.get("/v1/tables/"+tableID+"/records", tenant, user)
}

func (h *harness) getRecord(tableID, recordID, tenant, user string) apiResponse {
	h.t.Helper()
	return h.get("/v1/tables/"+tableID+"/records/"+recordID, tenant, user)
}

func (h *harness) queryRecords(tableID, tenant, user string, body map[string]any) apiResponse {
	h.t.Helper()
	return h.post("/v1/tables/"+tableID+"/records:query", body, tenant, user)
}

// dataOf returns the data object of one record payload.
func dataOf(record map[string]any) map[string]any {
	data, _ := record["data"].(map[string]any)
	return data
}

// linkValue returns the read shape of one link cell and whether it is present.
func linkValue(data map[string]any, fieldID string) (map[string]any, bool) {
	value, present := data[fieldID]
	if !present {
		return nil, false
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	return object, true
}

func linkLabel(value map[string]any) any {
	label, _ := value["label"]
	return label
}

func linkDangling(value map[string]any) bool {
	dangling, _ := value["dangling"].(bool)
	return dangling
}
