package policy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.Or(nil)

// errorCode extracts the typed API error code of an error.
func errorCode(err error) string {
	e, ok := errs.As(err)
	if !ok {
		return ""
	}
	return e.Code
}

// harness is the package-local view of the shared stack: the authorization
// service, the pool and the HTTP surface come from testutil.NewStack (app.Build
// plus the production middleware chain), and this file only adds the policy
// fixtures and the response helpers the tests assert on.
type harness struct {
	t testing.TB
	*testutil.Stack
	seed *testutil.Seed
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	s := testutil.NewStack(t)
	return &harness{t: t, Stack: s, seed: s.Seed()}
}

// as builds a request context for one subject, mirroring what the auth
// middleware installs.
func (h *harness) as(tenantID, userID string, scopes ...string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, userID)
	if len(scopes) > 0 {
		ctx = reqctx.WithScopes(ctx, scopes)
	}
	return ctx
}

// count runs a scalar count against the harness database.
func (h *harness) count(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.Pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		h.t.Fatalf("count query: %v", err)
	}
	return n
}

// --- fixtures ---

// tenant starts a new tenant through the identity service. Its first
// administrator is the natural owner of the fixture applications.
func (h *harness) tenant() *testutil.TenantRef {
	h.t.Helper()
	return h.seed.NewTenant()
}

// user creates one tenant member. The row is written directly because a
// fixture member carries no scopes and no usable password: the policy cases
// bind roles to it instead of relying on an account scope.
func (h *harness) user(tenantID, username string) string {
	h.t.Helper()
	id := testIDs.New()
	now := time.Now().UTC()
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO users (id, tenant_id, username, email, status, password_hash, scopes, auth_epoch, created_at, updated_at) "+
			"VALUES ($1,$2,$3,$4,'active','x','{}',0,$5,$5)",
		id, tenantID, username, username+"-"+id+"@example.com", now); err != nil {
		h.t.Fatalf("create user %s: %v", username, err)
	}
	return id
}

func (h *harness) group(tenantID, name string) string {
	h.t.Helper()
	id := testIDs.New()
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO groups (id, tenant_id, name, created_at) VALUES ($1,$2,$3,$4)",
		id, tenantID, name, time.Now().UTC()); err != nil {
		h.t.Fatalf("create group %s: %v", name, err)
	}
	return id
}

func (h *harness) join(groupID, userID, tenantID string) {
	h.t.Helper()
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO group_members (group_id, user_id, tenant_id, joined_at) VALUES ($1,$2,$3,$4)",
		groupID, userID, tenantID, time.Now().UTC()); err != nil {
		h.t.Fatalf("join group: %v", err)
	}
}

func (h *harness) leave(groupID, userID string) {
	h.t.Helper()
	if _, err := h.Pool.Exec(context.Background(),
		"DELETE FROM group_members WHERE group_id=$1 AND user_id=$2", groupID, userID); err != nil {
		h.t.Fatalf("leave group: %v", err)
	}
}

// app creates an application through the production path: the default table,
// the four system roles and the owner binding of its creator.
func (h *harness) app(tenantID, creatorID string) string {
	h.t.Helper()
	app, err := h.Runtime.Data.CreateApp(h.as(tenantID, creatorID), data.AppInput{Name: "app-" + testIDs.New()[17:]})
	if err != nil {
		h.t.Fatalf("create app: %v", err)
	}
	return app.ID
}

// table creates one table with the named text fields through the production
// path and returns its id together with the field ids by name.
func (h *harness) table(tenantID, userID, appID string, names ...string) (string, map[string]string) {
	h.t.Helper()
	inputs := make([]data.FieldInput, 0, len(names))
	for _, name := range names {
		inputs = append(inputs, data.FieldInput{Name: name, Type: fieldtype.Text})
	}
	table, err := h.Runtime.Data.CreateTable(h.as(tenantID, userID), appID, data.TableInput{
		Name: "tbl-" + testIDs.New()[17:], Fields: inputs,
	})
	if err != nil {
		h.t.Fatalf("create table: %v", err)
	}
	fields, err := h.Runtime.Data.ListFields(h.as(tenantID, userID), table.ID)
	if err != nil {
		h.t.Fatalf("list fields: %v", err)
	}
	byName := make(map[string]string, len(fields))
	for _, field := range fields {
		byName[field.Name] = field.ID
	}
	return table.ID, byName
}

// breakAudit makes every audit entry unwritable, so a business write that must
// carry an audit entry fails the way it does during an audit outage.
func (h *harness) breakAudit() {
	h.t.Helper()
	if _, err := h.Pool.Exec(context.Background(),
		"ALTER TABLE audit_logs ADD CONSTRAINT audit_outage CHECK (false) NOT VALID"); err != nil {
		h.t.Fatalf("break audit sink: %v", err)
	}
}

// auditActions lists the audit actions stored for one tenant.
func (h *harness) auditActions(tenantID string) []string {
	h.t.Helper()
	rows, err := h.Pool.Query(context.Background(),
		"SELECT action FROM audit_logs WHERE tenant_id=$1 ORDER BY created_at, id", tenantID)
	if err != nil {
		h.t.Fatalf("list audit actions: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			h.t.Fatalf("scan audit action: %v", err)
		}
		out = append(out, action)
	}
	if err := rows.Err(); err != nil {
		h.t.Fatalf("iterate audit actions: %v", err)
	}
	return out
}

// auditHas reports whether one audit action is stored for the tenant.
func (h *harness) auditHas(tenantID, action string) bool {
	h.t.Helper()
	for _, got := range h.auditActions(tenantID) {
		if got == action {
			return true
		}
	}
	return false
}
func (h *harness) roleID(appID, name string) string {
	h.t.Helper()
	var id string
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT id FROM roles WHERE app_id=$1 AND lower(name)=lower($2)", appID, name).Scan(&id); err != nil {
		h.t.Fatalf("role %s/%s: %v", appID, name, err)
	}
	return id
}

func (h *harness) roleFor(t testing.TB, appID string, role policy.SystemRole) policy.Role {
	t.Helper()
	id := h.roleID(appID, policy.SystemRoleName(role))
	for _, r := range h.seededRoles(t, appID) {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("system role %q not seeded in app %s", role, appID)
	return policy.Role{}
}

// seededRoles reads roles straight from SQL so fixtures do not depend on the
// authorization of the HTTP surface.
func (h *harness) seededRoles(t testing.TB, appID string) []policy.Role {
	t.Helper()
	rows, err := h.Pool.Query(context.Background(),
		"SELECT id, tenant_id, app_id, name, system, permissions::text, COALESCE(row_predicate::text,''), "+
			"COALESCE(field_perms::text,''), created_at, updated_at FROM roles WHERE app_id=$1 ORDER BY created_at, id", appID)
	if err != nil {
		t.Fatalf("list roles: %v", err)
	}
	defer rows.Close()
	var out []policy.Role
	for rows.Next() {
		var (
			r                     policy.Role
			perms, pred, fieldRaw string
		)
		if err := rows.Scan(&r.ID, &r.TenantID, &r.AppID, &r.Name, &r.System, &perms, &pred, &fieldRaw, &r.CreatedAt, &r.UpdatedAt); err != nil {
			t.Fatalf("scan role: %v", err)
		}
		if err := json.Unmarshal([]byte(perms), &r.Permissions); err != nil {
			t.Fatalf("decode permissions: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate roles: %v", err)
	}
	return out
}

// bind attaches a role through the service, acting as the app owner.
func (h *harness) bind(t testing.TB, tenantID, appID string, role policy.Role, principalType policy.PrincipalType, principalID string, resourceType policy.BindingResourceType, resourceID string) policy.RoleBinding {
	t.Helper()
	ctx := h.as(tenantID, h.ownerOf(t, appID))
	binding, err := h.Runtime.Policy.CreateBinding(ctx, appID, policy.RoleBinding{
		RoleID: role.ID, PrincipalType: principalType, PrincipalID: principalID,
		ResourceType: resourceType, ResourceID: resourceID,
	})
	if err != nil {
		t.Fatalf("bind %s: %v", role.Name, err)
	}
	return binding
}

func (h *harness) ownerOf(t testing.TB, appID string) string {
	t.Helper()
	var id string
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT b.principal_id FROM role_bindings b JOIN roles r ON r.id=b.role_id "+
			"WHERE b.app_id=$1 AND r.system=true AND r.name=$2 AND b.resource_type='app' LIMIT 1",
		appID, policy.SystemRoleName(policy.SystemOwner)).Scan(&id); err != nil {
		t.Fatalf("owner of %s: %v", appID, err)
	}
	return id
}

// decide runs a service decision for a subject and fails the test on internal
// errors, so assertion helpers only carry the decision.
func (h *harness) decide(ctx context.Context, sub policy.Subject, res policy.Resource, perm policy.Permission) policy.Decision {
	h.t.Helper()
	d, err := h.Runtime.Policy.Decide(ctx, sub, res, perm)
	if err != nil {
		h.t.Fatalf("decide %s: %v", perm, err)
	}
	return d
}

func (h *harness) describe(ctx context.Context, sub policy.Subject, res policy.Resource, fields []string) policy.Description {
	h.t.Helper()
	d, err := h.Runtime.Policy.Describe(ctx, sub, res, fields)
	if err != nil {
		h.t.Fatalf("describe %s: %v", res.ID, err)
	}
	return d
}

// --- HTTP helpers ---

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

func (r apiResponse) str(key string) string {
	v, _ := r.body[key].(string)
	return v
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

// do sends one request authenticated by the X-Test-* headers.
func (h *harness) do(method, path string, body any, tenantID, userID string, scopes ...string) apiResponse {
	h.t.Helper()
	req := h.newRequest(method, path, body)
	if tenantID != "" {
		req.Header.Set(testutil.HeaderTenant, tenantID)
	}
	if userID != "" {
		req.Header.Set(testutil.HeaderUser, userID)
	}
	if len(scopes) > 0 {
		req.Header.Set(testutil.HeaderScopes, strings.Join(scopes, ","))
	}
	return h.roundTrip(req, nil)
}

// doWith sends one request with the given client, so a case can act as a real
// session (for example a platform administrator whose token carries no
// tenant).
func (h *harness) doWith(client *http.Client, method, path string, body any) apiResponse {
	h.t.Helper()
	return h.roundTrip(h.newRequest(method, path, body), client)
}

func (h *harness) newRequest(method, path string, body any) *http.Request {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, h.Server.URL+path, reader)
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func (h *harness) roundTrip(req *http.Request, client *http.Client) apiResponse {
	h.t.Helper()
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		h.t.Fatalf("read body: %v", err)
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

// newPolicyService is the one policy construction call of the package tests.
// testutil.Stack builds the complete graph, so the cases that need a variant
// instance (a peer for cross-instance invalidation, an isolated cache with no
// event listener, a fresh pool for a benchmark) go through this helper instead
// of adding a second assembly site.
// seam: policy 变体实例：跨实例缓存失效、隔离缓存与 benchmark 都要独立构造，Stack 表达不了
func newPolicyService(d policy.Deps) *policy.Service { return policy.New(d) }

// newBenchService assembles the authorization service over a fresh database for
// a benchmark. testutil.NewStack takes a *testing.T, so a benchmark seeds the
// rows the cached decision path reads (a tenant and an app owner binding)
// through the policy composition API instead of the whole stack.
func newBenchService(b *testing.B) (*policy.Service, string, string, string) {
	b.Helper()
	pool := testutil.Pool(b)
	svc := newPolicyService(policy.Deps{Pool: pool, Log: slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))})
	tenantID, ownerID, appID := testIDs.New(), testIDs.New(), testIDs.New()
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		"INSERT INTO tenants (id, name, status, created_at, updated_at) VALUES ($1,$2,'active',$3,$3)",
		tenantID, "bench-"+tenantID, time.Now().UTC()); err != nil {
		b.Fatalf("create bench tenant: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		b.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := svc.SeedSystemRoles(ctx, tx, tenantID, appID); err != nil {
		b.Fatalf("seed roles: %v", err)
	}
	if _, err := svc.EnsureOwnerBinding(ctx, tx, tenantID, appID, ownerID); err != nil {
		b.Fatalf("bind owner: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		b.Fatalf("commit bench fixture: %v", err)
	}
	return svc, tenantID, ownerID, appID
}

// waitBudget sizes the window in which the cache's own refresh has to show up.
// Same rule as internal/collab's waitBudget: the default gate runs up to
// GOMAXPROCS test binaries, each with its own PostgreSQL and LISTEN connection,
// so "after the TTL" has to scale with that load. Test files cannot be imported
// across packages, so the rule is spelled again here.
func waitBudget(base time.Duration) time.Duration {
	if raw := os.Getenv("ONP_COLLAB_WAIT_TIMEOUT"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			panic("ONP_COLLAB_WAIT_TIMEOUT must be a positive duration, got " + raw)
		}
		return parsed
	}
	concurrency := runtime.GOMAXPROCS(0)
	if concurrency < 1 {
		concurrency = 1
	}
	return base * time.Duration(concurrency)
}
