package comments_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.Or(nil)

// harness is the shared stack plus the comment fixtures. The service graph and
// the HTTP surface come from testutil.NewStack (app.Build and the production
// middleware chain); this file only adds the tenant fixture, the role bindings
// and the response helpers the assertions read.
type harness struct {
	t testing.TB
	*testutil.Stack
	seed *testutil.Seed
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	stack := testutil.NewStack(t)
	return &harness{t: t, Stack: stack, seed: stack.Seed()}
}

// fixture is one tenant with its owner, one table and one record of that table.
type fixture struct {
	TenantID string
	OwnerID  string
	AppID    string
	TableID  string
	RecordID string
}

// fixture builds a tenant through the production identity and data paths, so
// the owner binding every fixture app carries is the production one.
func (h *harness) fixture() fixture {
	h.t.Helper()
	tnt := h.seed.NewTenant()
	app := tnt.App()
	table := app.Table()
	record := table.Record(map[string]any{data.PrimaryFieldName: "记录一"})
	return fixture{
		TenantID: tnt.TenantID, OwnerID: tnt.UserID, AppID: app.AppID,
		TableID: table.TableID(), RecordID: record.RecordID,
	}
}

// ctx builds a service-level context for one tenant and user.
func (h *harness) ctx(tenantID, userID string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, userID)
	return reqctx.WithRequestID(ctx, "req-"+testIDs.New())
}

// user creates one tenant member. The row is written directly because a
// fixture member carries no account scope: the permission cases bind a role to
// it instead.
func (h *harness) user(tenantID, username string) string {
	h.t.Helper()
	id := testIDs.New()
	now := time.Now().UTC()
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO users (id, tenant_id, username, email, status, password_hash, scopes, auth_epoch, created_at, updated_at) "+
			"VALUES ($1,$2,$3,$4,'active','x','{}'::text[],0,$5,$5)",
		id, tenantID, username, username+"-"+id+"@example.test", now); err != nil {
		h.t.Fatalf("create user %s: %v", username, err)
	}
	return id
}

// bindRole creates a custom role with the given permissions and binds it to the
// fixture table, which is the only level a scoped role can be bound to.
func (h *harness) bindRole(f fixture, userID string, permissions map[string][]string) policy.Role {
	h.t.Helper()
	return h.bindScopedRole(f, userID, permissions, nil)
}

// bindScopedRole additionally carries a row predicate, which is what restricts
// a binding to a subset of the records of the table.
func (h *harness) bindScopedRole(f fixture, userID string, permissions map[string][]string, predicate map[string]any) policy.Role {
	h.t.Helper()
	ctx := h.ctx(f.TenantID, f.OwnerID)
	in := policy.RoleInput{Name: "role-" + testIDs.New()[17:], Permissions: permissions}
	if predicate != nil {
		raw, err := json.Marshal(predicate)
		if err != nil {
			h.t.Fatalf("marshal predicate: %v", err)
		}
		in.RowPredicate = raw
	}
	role, err := h.Runtime.Policy.CreateRole(ctx, f.AppID, in)
	if err != nil {
		h.t.Fatalf("create role: %v", err)
	}
	if _, err := h.Runtime.Policy.CreateBinding(ctx, f.AppID, policy.RoleBinding{
		RoleID: role.ID, PrincipalType: policy.PrincipalUser, PrincipalID: userID,
		ResourceType: policy.BindTable, ResourceID: f.TableID,
	}); err != nil {
		h.t.Fatalf("create binding: %v", err)
	}
	return role
}

// primaryFieldID returns the index column of the fixture table.
func (h *harness) primaryFieldID(f fixture) string {
	h.t.Helper()
	fields, err := h.Runtime.Data.ListFields(h.ctx(f.TenantID, f.OwnerID), f.TableID)
	if err != nil {
		h.t.Fatalf("list fields: %v", err)
	}
	for _, field := range fields {
		if field.IsPrimary {
			return field.ID
		}
	}
	h.t.Fatalf("table %s has no primary field", f.TableID)
	return ""
}

// tableSeq reads the table sequence number, the record-write counter a comment
// must never advance.
func (h *harness) tableSeq(tableID string) int64 {
	h.t.Helper()
	var seq int64
	if err := h.Pool.QueryRow(context.Background(), "SELECT seq FROM tables WHERE id=$1", tableID).Scan(&seq); err != nil {
		h.t.Fatalf("read table seq: %v", err)
	}
	return seq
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
	items, _ := r.body["items"].([]any)
	return items
}

func (r apiResponse) item(i int) map[string]any {
	items := r.items()
	if i >= len(items) {
		return map[string]any{}
	}
	value, _ := items[i].(map[string]any)
	return value
}

func (h *harness) do(method, path, tenant, user string, body any) apiResponse {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal request: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, h.Server.URL+path, reader)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tenant != "" {
		req.Header.Set(testutil.HeaderTenant, tenant)
	}
	if user != "" {
		req.Header.Set(testutil.HeaderUser, user)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		h.t.Fatalf("read response: %v", err)
	}
	out := apiResponse{status: res.StatusCode, raw: raw}
	if len(bytes.TrimSpace(raw)) > 0 {
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			out.body = decoded
		}
	}
	return out
}

func (h *harness) postComment(f fixture, userID string, body map[string]any) apiResponse {
	return h.do(http.MethodPost, "/v1/records/"+f.RecordID+"/comments", f.TenantID, userID, body)
}

func (h *harness) listComments(f fixture, userID, query string) apiResponse {
	path := "/v1/records/" + f.RecordID + "/comments"
	if query != "" {
		path += "?" + query
	}
	return h.do(http.MethodGet, path, f.TenantID, userID, nil)
}

func (h *harness) patchComment(tenantID, userID, commentID string, body map[string]any) apiResponse {
	return h.do(http.MethodPatch, "/v1/comments/"+commentID, tenantID, userID, body)
}

func (h *harness) deleteComment(tenantID, userID, commentID string) apiResponse {
	return h.do(http.MethodDelete, "/v1/comments/"+commentID, tenantID, userID, nil)
}

// anotherRecord creates a second record of the fixture table through the record
// write API, so a test can build a cross-record reply target.
func (h *harness) anotherRecord(f fixture) string {
	h.t.Helper()
	res := h.do(http.MethodPost, "/v1/tables/"+f.TableID+"/records", f.TenantID, f.OwnerID,
		map[string]any{"data": map[string]any{h.primaryFieldID(f): "记录二"}})
	if res.status != http.StatusCreated {
		h.t.Fatalf("create second record = %d %s", res.status, res.raw)
	}
	id, _ := res.body["id"].(string)
	return id
}
