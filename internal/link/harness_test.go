package link_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestMain starts the shared database. The relation types are no longer
// installed into a process registry here: the composition root builds the one
// registry of the application, and the tests that need a standalone one call
// stackRegistry.
func TestMain(m *testing.M) {
	testutil.Main(m)
}

// stackRegistry is the declaration set the application is built with: the M1
// types plus the relation types this slice declares.
func stackRegistry(tb testing.TB) *fieldtype.Registry {
	tb.Helper()
	reg, err := fieldtype.New(append(fieldtype.M1Registrations(), link.Registrations()...)...)
	if err != nil {
		tb.Fatalf("build field type registry: %v", err)
	}
	return reg
}

var testIDs = idgen.Or(nil)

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

// harness is the package-local view of the shared stack: the service graph (link
// registered, the write validator and the read decorator installed) and the HTTP
// surface come from testutil.NewStack; this file only adds the fixtures and the
// statement counter the read-summary cases assert on.
type harness struct {
	t testing.TB
	*testutil.Stack
	seed    *testutil.Seed
	counter *countingQuerier
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWith(t, testutil.StackOptions{})
}

// newHarnessWith builds the same harness with explicit construction options. A
// test that asserts on persisted alerts passes KeepAuditIdle so it owns the
// alert queue and FlushAlerts is deterministic.
func newHarnessWith(t *testing.T, opts testutil.StackOptions) *harness {
	t.Helper()
	s := testutil.NewStackWith(t, opts)
	counter := newCountingQuerier(s.Pool)
	// The decorator seam is public: the same production decorator reads through
	// the counted querier, so the statement-count assertions observe the real
	// read path instead of a rebuilt service.
	s.Runtime.Query.SetDecorator(link.NewDecorator(link.Deps{
		Registry: stackRegistry(t), Targets: s.Runtime.Records, Querier: counter,
	}))
	return &harness{t: t, Stack: s, seed: s.Seed(), counter: counter}
}

// ctx builds a service-level context for one tenant and user.
func (h *harness) ctx(tenantID, userID string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, userID)
	return reqctx.WithRequestID(ctx, "req-"+testIDs.New())
}

// --- fixtures ---

// tenant starts a new tenant through the identity service. Its first
// administrator owns the applications these fixtures create.
func (h *harness) tenant() *testutil.TenantRef {
	h.t.Helper()
	return h.seed.NewTenant()
}

func (h *harness) user(tenantID, username string, scopes ...string) string {
	h.t.Helper()
	id := testIDs.New()
	now := time.Now().UTC()
	if scopes == nil {
		scopes = []string{}
	}
	if _, err := h.Pool.Exec(context.Background(),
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
	app, err := h.Runtime.Data.CreateApp(h.ctx(tenantID, userID), data.AppInput{Name: name})
	if err != nil {
		h.t.Fatalf("create app %q: %v", name, err)
	}
	tables, err := h.Runtime.Data.ListTables(h.ctx(tenantID, userID), app.ID)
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
	table, err := h.Runtime.Data.CreateTable(h.ctx(tenantID, userID), appID, data.TableInput{Name: name})
	if err != nil {
		h.t.Fatalf("create table %q: %v", name, err)
	}
	return table.ID
}

func (h *harness) addField(tenantID, userID, tableID string, in data.FieldInput) data.Field {
	h.t.Helper()
	field, err := h.Runtime.Data.CreateField(h.ctx(tenantID, userID), tableID, in)
	if err != nil {
		h.t.Fatalf("create field %q: %v", in.Name, err)
	}
	return field
}

func (h *harness) tryAddField(tenantID, userID, tableID string, in data.FieldInput) (data.Field, error) {
	h.t.Helper()
	return h.Runtime.Data.CreateField(h.ctx(tenantID, userID), tableID, in)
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
	fields, err := h.Runtime.Data.ListFields(h.ctx(tenantID, userID), tableID)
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
	role, err := h.Runtime.Policy.CreateRole(ctx, appID, in)
	if err != nil {
		h.t.Fatalf("create role: %v", err)
	}
	if _, err := h.Runtime.Policy.CreateBinding(ctx, appID, policy.RoleBinding{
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
	if err := h.Pool.QueryRow(context.Background(), query, args...).Scan(&total); err != nil {
		h.t.Fatalf("count %q: %v", query, err)
	}
	return total
}

func (h *harness) recordData(recordID string) map[string]any {
	h.t.Helper()
	var raw []byte
	if err := h.Pool.QueryRow(context.Background(), "SELECT data FROM records WHERE id=$1", recordID).Scan(&raw); err != nil {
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
	httpReq, err := http.NewRequest(req.method, h.Server.URL+req.path, reader)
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
	httpReq.Header.Set(testutil.HeaderRequest, "req-"+testIDs.New())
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
