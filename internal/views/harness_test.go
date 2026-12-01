package views_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.Or(nil)

// harness is the package-local view of the shared stack: the service graph and
// the HTTP surface come from testutil.NewStack (app.Build and the production
// middleware chain), and this file only adds the views fixtures and the
// response helpers the assertions read.
type harness struct {
	t testing.TB
	*testutil.Stack
	seed *testutil.Seed
}

func newHarness(t testing.TB) *harness {
	t.Helper()
	s := testutil.NewStackWith(t, testutil.StackOptions{})
	return &harness{t: t, Stack: s, seed: s.Seed()}
}

// ctx builds a service-level context for one tenant and user.
func (h *harness) ctx(tenantID, userID string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, userID)
	return reqctx.WithRequestID(ctx, "req-"+testIDs.New())
}

// --- fixtures ---

// tenant starts a new tenant through the identity service. Its first
// administrator owns the applications this package builds, so the owner
// binding of a fixture app is the one the production path installs.
func (h *harness) tenant() *testutil.TenantRef {
	h.t.Helper()
	return h.seed.NewTenant()
}

// workTable returns the fixture application and a table of it, created through
// the production CreateTable path: primary field, system fields and the default
// grid view. The default table CreateApp installed stays untouched for the case
// that asserts it.
func (h *harness) workTable(tnt *testutil.TenantRef) (string, string) {
	h.t.Helper()
	app := tnt.App()
	return app.AppID, app.Table().TableID()
}

// defaultTable returns the application and the default table the production
// CreateApp path installed.
func (h *harness) defaultTable(tnt *testutil.TenantRef) (string, string) {
	h.t.Helper()
	app := tnt.App()
	tables, err := h.Runtime.Data.ListTables(h.ctx(tnt.TenantID, tnt.UserID), app.AppID)
	if err != nil {
		h.t.Fatalf("list tables: %v", err)
	}
	if len(tables) != 1 {
		h.t.Fatalf("expected one default table, got %d", len(tables))
	}
	return app.AppID, tables[0].ID
}

// user creates one tenant member. The row is written directly because a
// fixture member carries no scopes and no usable password: the permission
// cases bind a role to it instead of relying on an account scope.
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

func (h *harness) addField(tenantID, userID, tableID string, in data.FieldInput) data.Field {
	h.t.Helper()
	field, err := h.Runtime.Data.CreateField(h.ctx(tenantID, userID), tableID, in)
	if err != nil {
		h.t.Fatalf("create field %q: %v", in.Name, err)
	}
	return field
}

// fields loads the active fields of one table.
func (h *harness) fields(tenantID, userID, tableID string) []data.Field {
	h.t.Helper()
	fields, err := h.Runtime.Data.ListFields(h.ctx(tenantID, userID), tableID)
	if err != nil {
		h.t.Fatalf("list fields: %v", err)
	}
	return fields
}

// primaryField returns the index column of a table.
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

// setViewLimit lowers limit.view_count for one tenant.
func (h *harness) setViewLimit(tenantID string, value int) {
	h.t.Helper()
	actor := configsvc.Actor{UserID: testIDs.New(), TenantID: tenantID, Scopes: []string{"tenant_admin"}}
	if _, err := h.Runtime.Config.SetTenantLimits(h.ctx(tenantID, actor.UserID), actor, tenantID,
		map[string]int{configsvc.KeyViewCount: value}); err != nil {
		h.t.Fatalf("set view limit: %v", err)
	}
}

// auditCount counts the audit rows of one action in a tenant.
func (h *harness) auditCount(tenantID, action string) int {
	h.t.Helper()
	var total int
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM audit_logs WHERE tenant_id=$1 AND action=$2", tenantID, action).Scan(&total); err != nil {
		h.t.Fatalf("count audit rows: %v", err)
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

// warnings returns the records warnings of a response.
func (r apiResponse) warnings() []any {
	value, _ := r.body["warnings"].([]any)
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

func (h *harness) listViews(tableID, tenant, user string) apiResponse {
	return h.get("/v1/tables/"+tableID+"/views", tenant, user)
}

func (h *harness) createView(tableID, tenant, user string, body any) apiResponse {
	return h.do(request{method: http.MethodPost, path: "/v1/tables/" + tableID + "/views", body: body, tenant: tenant, user: user})
}

func (h *harness) getView(viewID, tenant, user string) apiResponse {
	return h.get("/v1/views/"+viewID, tenant, user)
}

func (h *harness) patchView(viewID, tenant, user string, body any) apiResponse {
	return h.do(request{method: http.MethodPatch, path: "/v1/views/" + viewID, body: body, tenant: tenant, user: user})
}

func (h *harness) deleteView(viewID, tenant, user string) apiResponse {
	return h.do(request{method: http.MethodDelete, path: "/v1/views/" + viewID, tenant: tenant, user: user})
}

func (h *harness) duplicateView(viewID, tenant, user string) apiResponse {
	return h.do(request{method: http.MethodPost, path: "/v1/views/" + viewID + "/duplicate", tenant: tenant, user: user})
}

func (h *harness) viewRecords(viewID, tenant, user, queryString string) apiResponse {
	path := "/v1/views/" + viewID + "/records"
	if queryString != "" {
		path += "?" + queryString
	}
	return h.get(path, tenant, user)
}

// createRecord creates one record through the write API.
func (h *harness) createRecord(tableID, tenant, user string, cellData map[string]any) map[string]any {
	h.t.Helper()
	res := h.do(request{method: http.MethodPost, path: "/v1/tables/" + tableID + "/records",
		body: map[string]any{"data": cellData}, tenant: tenant, user: user})
	if res.status != http.StatusCreated {
		h.t.Fatalf("create record: %d %s", res.status, res.raw)
	}
	return res.body
}

// --- assertions ---

func recordIDs(res apiResponse) []string {
	out := make([]string, 0, len(res.items()))
	for _, item := range res.items() {
		record, _ := item.(map[string]any)
		id, _ := record["id"].(string)
		out = append(out, id)
	}
	return out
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

func configOf(view map[string]any) map[string]any {
	config, _ := view["config"].(map[string]any)
	return config
}

// fieldEntries returns the field settings of a view config in stored order.
func fieldEntries(view map[string]any) []map[string]any {
	entries, _ := configOf(view)["fields"].([]any)
	out := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		item, _ := entry.(map[string]any)
		out = append(out, item)
	}
	return out
}

// entryFields returns the field IDs of a view config in stored order.
func entryFields(view map[string]any) []string {
	out := make([]string, 0)
	for _, entry := range fieldEntries(view) {
		id, _ := entry["field"].(string)
		out = append(out, id)
	}
	return out
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
