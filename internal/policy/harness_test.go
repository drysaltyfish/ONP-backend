package policy_test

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

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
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

// errorCode extracts the typed API error code of an error.
func errorCode(err error) string {
	e, ok := errs.As(err)
	if !ok {
		return ""
	}
	return e.Code
}

// auditRecorder captures audit events written inside handler transactions.
type auditRecorder struct {
	mu     sync.Mutex
	events []ports.AuditEvent
}

func (a *auditRecorder) Record(_ context.Context, _ pgx.Tx, ev ports.AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, ev)
	return nil
}

func (a *auditRecorder) actions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.events))
	for _, ev := range a.events {
		out = append(out, ev.Action)
	}
	return out
}

func (a *auditRecorder) has(action string) bool {
	for _, got := range a.actions() {
		if got == action {
			return true
		}
	}
	return false
}

// fakeFieldChecker stands in for the data-model slice: it knows which field
// IDs belong to a table.
type fakeFieldChecker struct {
	mu     sync.Mutex
	fields map[string][]string
}

func newFakeFieldChecker() *fakeFieldChecker {
	return &fakeFieldChecker{fields: map[string][]string{}}
}

func (f *fakeFieldChecker) set(tableID string, ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fields[tableID] = ids
}

func (f *fakeFieldChecker) MissingFields(_ context.Context, _ db.Querier, _, tableID string, ids []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	owned := map[string]bool{}
	for _, id := range f.fields[tableID] {
		owned[id] = true
	}
	var missing []string
	for _, id := range ids {
		if !owned[id] {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// fakeResourceChecker stands in for app/table ownership owned by slice 06.
type fakeResourceChecker struct {
	mu       sync.Mutex
	existing map[string]bool
}

func newFakeResourceChecker() *fakeResourceChecker {
	return &fakeResourceChecker{existing: map[string]bool{}}
}

func (f *fakeResourceChecker) add(tenantID, appID, resourceType, resourceID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.existing[strings.Join([]string{tenantID, appID, resourceType, resourceID}, "/")] = true
}

func (f *fakeResourceChecker) Exists(_ context.Context, _ db.Querier, tenantID, appID, resourceType, resourceID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.existing[strings.Join([]string{tenantID, appID, resourceType, resourceID}, "/")], nil
}

type harness struct {
	t     testing.TB
	pool  *pgxpool.Pool
	clock *clock.Fixed
	svc   *policy.Service
	ts    *httptest.Server
	audit *auditRecorder
	field *fakeFieldChecker
	res   *fakeResourceChecker
}

func newHarness(t testing.TB) *harness {
	t.Helper()
	rec := &auditRecorder{}
	h := buildHarness(t, testutil.Pool(t), &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}, rec)
	h.audit = rec
	return h
}

// withSink rebuilds the HTTP surface over the same database and clock but with
// a different audit sink, so a test can seed fixtures through a healthy sink
// and then exercise one write while audit is failing.
func (h *harness) withSink(sink ports.AuditSink) *harness {
	h.t.Helper()
	return buildHarness(h.t, h.pool, h.clock, sink)
}

func buildHarness(t testing.TB, pool *pgxpool.Pool, clk *clock.Fixed, sink ports.AuditSink) *harness {
	t.Helper()
	fields := newFakeFieldChecker()
	resources := newFakeResourceChecker()
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	svc := policy.New(policy.Deps{
		Pool: pool, Clock: clk, Audit: sink, Log: log,
		Fields: fields, Resources: resources,
	})
	h := &harness{t: t, pool: pool, clock: clk, svc: svc, field: fields, res: resources}
	h.ts = h.newServer(svc)
	t.Cleanup(h.ts.Close)
	return h
}

// count runs a scalar count against the harness database.
func (h *harness) count(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		h.t.Fatalf("count query: %v", err)
	}
	return n
}

func (h *harness) newServer(svc *policy.Service) *httptest.Server {
	r := chi.NewRouter()
	r.Use(httpx.RequestID)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if v := r.Header.Get("X-Test-Tenant"); v != "" {
				ctx = reqctx.WithTenantID(ctx, v)
			}
			if v := r.Header.Get("X-Test-User"); v != "" {
				ctx = reqctx.WithUserID(ctx, v)
			}
			if v := r.Header.Get("X-Test-Scopes"); v != "" {
				ctx = reqctx.WithScopes(ctx, strings.Split(v, ","))
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	})
	r.Route("/v1", func(v1 chi.Router) { svc.Mount(v1) })
	return httptest.NewServer(r)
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

func (h *harness) user(tenantID, username string) string {
	h.t.Helper()
	id := testIDs.New()
	now := h.clock.Now()
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO users (id, tenant_id, username, email, status, password_hash, scopes, auth_epoch, created_at, updated_at) "+
			"VALUES ($1,$2,$3,$4,'active','x','{}',0,$5,$5)",
		id, tenantID, username, username+"@example.com", now); err != nil {
		h.t.Fatalf("create user %s: %v", username, err)
	}
	return id
}

func (h *harness) group(tenantID, name string) string {
	h.t.Helper()
	id := testIDs.New()
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO groups (id, tenant_id, name, created_at) VALUES ($1,$2,$3,$4)",
		id, tenantID, name, h.clock.Now()); err != nil {
		h.t.Fatalf("create group %s: %v", name, err)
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

func (h *harness) leave(groupID, userID string) {
	h.t.Helper()
	if _, err := h.pool.Exec(context.Background(),
		"DELETE FROM group_members WHERE group_id=$1 AND user_id=$2", groupID, userID); err != nil {
		h.t.Fatalf("leave group: %v", err)
	}
}

// app seeds the four system roles and binds the creator as owner, exactly as
// slice 06 does inside its creation transaction.
func (h *harness) app(tenantID, creatorID string) string {
	h.t.Helper()
	appID := testIDs.New()
	tx, err := h.pool.Begin(context.Background())
	if err != nil {
		h.t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := h.svc.SeedSystemRoles(context.Background(), tx, tenantID, appID); err != nil {
		h.t.Fatalf("seed roles: %v", err)
	}
	if _, err := h.svc.EnsureOwnerBinding(context.Background(), tx, tenantID, appID, creatorID); err != nil {
		h.t.Fatalf("bind owner: %v", err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		h.t.Fatalf("commit app fixture: %v", err)
	}
	return appID
}

func (h *harness) roleID(appID, name string) string {
	h.t.Helper()
	var id string
	if err := h.pool.QueryRow(context.Background(),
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
	rows, err := h.pool.Query(context.Background(),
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
	binding, err := h.svc.CreateBinding(ctx, appID, policy.RoleBinding{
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
	if err := h.pool.QueryRow(context.Background(),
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
	d, err := h.svc.Decide(ctx, sub, res, perm)
	if err != nil {
		h.t.Fatalf("decide %s: %v", perm, err)
	}
	return d
}

func (h *harness) checkField(ctx context.Context, sub policy.Subject, res policy.Resource, fieldID string, mode policy.FieldMode) policy.Decision {
	h.t.Helper()
	d, err := h.svc.CheckField(ctx, sub, res, fieldID, mode)
	if err != nil {
		h.t.Fatalf("check field %s: %v", fieldID, err)
	}
	return d
}

func (h *harness) describe(ctx context.Context, sub policy.Subject, res policy.Resource, fields []string) policy.Description {
	h.t.Helper()
	d, err := h.svc.Describe(ctx, sub, res, fields)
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

func (h *harness) do(method, path string, body any, tenantID, userID string, scopes ...string) apiResponse {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, h.ts.URL+path, reader)
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tenantID != "" {
		req.Header.Set("X-Test-Tenant", tenantID)
	}
	if userID != "" {
		req.Header.Set("X-Test-User", userID)
	}
	if len(scopes) > 0 {
		req.Header.Set("X-Test-Scopes", strings.Join(scopes, ","))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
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
