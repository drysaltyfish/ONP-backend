package records_test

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
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/records"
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

// recordingAlert keeps the alerts raised by the broadcast path.
type recordingAlert struct {
	mu     sync.Mutex
	events []ports.AlertEvent
}

func (a *recordingAlert) Emit(_ context.Context, ev ports.AlertEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, ev)
}

func (a *recordingAlert) list() []ports.AlertEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]ports.AlertEvent(nil), a.events...)
}

// recordingPublisher captures the broadcast payloads and can be made to fail.
type recordingPublisher struct {
	mu     sync.Mutex
	events []records.Event
	fail   bool
	calls  int
}

func (p *recordingPublisher) Publish(_ context.Context, events []records.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.fail {
		return errors.New("subscribers unavailable")
	}
	p.events = append(p.events, events...)
	return nil
}

func (p *recordingPublisher) setFail(fail bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fail = fail
}

func (p *recordingPublisher) list() []records.Event {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]records.Event(nil), p.events...)
}

func (p *recordingPublisher) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = nil
	p.calls = 0
}

type harness struct {
	t         testing.TB
	pool      *pgxpool.Pool
	clock     *clock.Fixed
	ids       *idgen.ULID
	records   *records.Service
	data      *data.Service
	policy    *policy.Service
	config    *configsvc.Service
	audit     *audit.Service
	sink      *switchableAudit
	alert     *recordingAlert
	publisher *recordingPublisher
	ts        *httptest.Server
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
		alert: &recordingAlert{}, publisher: &recordingPublisher{},
	}
	h.sink = &switchableAudit{sink: auditSvc}
	h.data = data.New(data.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: h.sink, Policy: policySvc, Config: cfg,
	})
	h.records = records.New(records.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: h.sink, Alert: h.alert,
		Policy: policySvc, Config: cfg, Tables: h.data, Publisher: h.publisher,
	})
	h.ts = h.newServer()
	t.Cleanup(h.ts.Close)
	return h
}

func (h *harness) failAudit(fail bool) { h.sink.setFail(fail) }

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
		h.records.Mount(v1)
	})
	return httptest.NewServer(r)
}

// ctx builds a service-level request context for a tenant and user.
func (h *harness) ctx(tenantID, userID string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, userID)
	ctx = reqctx.WithRequestID(ctx, "req-"+testIDs.New())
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
	ctx := h.ctx(tenantID, userID)
	app, err := h.data.CreateApp(ctx, data.AppInput{Name: name})
	if err != nil {
		h.t.Fatalf("create app %q: %v", name, err)
	}
	tables, err := h.data.ListTables(ctx, app.ID)
	if err != nil {
		h.t.Fatalf("list tables: %v", err)
	}
	if len(tables) != 1 {
		h.t.Fatalf("expected one default table, got %d", len(tables))
	}
	return app.ID, tables[0].ID
}

// addField appends one field to a table and returns its definition.
func (h *harness) addField(tenantID, userID, tableID string, in data.FieldInput) data.Field {
	h.t.Helper()
	field, err := h.data.CreateField(h.ctx(tenantID, userID), tableID, in)
	if err != nil {
		h.t.Fatalf("create field %q: %v", in.Name, err)
	}
	return field
}

// fieldByName loads one field of a table by display name.
func (h *harness) fieldByName(tenantID, userID, tableID, name string) data.Field {
	h.t.Helper()
	fields, err := h.data.ListFields(h.ctx(tenantID, userID), tableID)
	if err != nil {
		h.t.Fatalf("list fields: %v", err)
	}
	for _, field := range fields {
		if field.Name == name {
			return field
		}
	}
	h.t.Fatalf("field %q not found", name)
	return data.Field{}
}

// roleWithScope creates a custom role and binds it to a table for one user.
func (h *harness) roleWithScope(tenantID, adminID, appID, tableID, userID string, permissions map[string][]string, predicate map[string]any, fieldPerms map[string]any) policy.Role {
	h.t.Helper()
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, adminID)
	ctx = reqctx.WithRequestID(ctx, "req-"+testIDs.New())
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

// --- database assertions ---

func (h *harness) countRows(query string, args ...any) int {
	h.t.Helper()
	var total int
	if err := h.pool.QueryRow(context.Background(), query, args...).Scan(&total); err != nil {
		h.t.Fatalf("count %q: %v", query, err)
	}
	return total
}

func (h *harness) tableRow(tableID string) data.Table {
	h.t.Helper()
	var table data.Table
	if err := h.pool.QueryRow(context.Background(),
		"SELECT id, tenant_id, app_id, name, seq, auto_number_seq, record_count, field_count, created_at, updated_at, deleted_at "+
			"FROM tables WHERE id=$1", tableID).
		Scan(&table.ID, &table.TenantID, &table.AppID, &table.Name, &table.Seq, &table.AutoNumberSeq,
			&table.RecordCount, &table.FieldCount, &table.CreatedAt, &table.UpdatedAt, &table.DeletedAt); err != nil {
		h.t.Fatalf("read table: %v", err)
	}
	return table
}

func (h *harness) operationSeqs(tableID string) []int64 {
	h.t.Helper()
	rows, err := h.pool.Query(context.Background(), "SELECT seq FROM operations WHERE table_id=$1 ORDER BY seq", tableID)
	if err != nil {
		h.t.Fatalf("read operations: %v", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			h.t.Fatalf("scan seq: %v", err)
		}
		out = append(out, seq)
	}
	return out
}

func (h *harness) operationStatus(tableID string) []string {
	h.t.Helper()
	rows, err := h.pool.Query(context.Background(),
		"SELECT broadcast_status FROM operations WHERE table_id=$1 ORDER BY seq", tableID)
	if err != nil {
		h.t.Fatalf("read operations: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			h.t.Fatalf("scan status: %v", err)
		}
		out = append(out, status)
	}
	return out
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

func (r apiResponse) number(key string) int64 {
	value, _ := r.body[key].(float64)
	return int64(value)
}

func (r apiResponse) obj(key string) map[string]any {
	value, _ := r.body[key].(map[string]any)
	return value
}

func (r apiResponse) list(key string) []any {
	value, _ := r.body[key].([]any)
	return value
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

// send performs one request and reports transport errors instead of failing,
// so concurrency tests can run it from goroutines.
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
	if len(req.scopes) > 0 {
		httpReq.Header.Set("X-Test-Scopes", strings.Join(req.scopes, ","))
	}
	httpReq.Header.Set("X-Test-Request", "req-"+testIDs.New())
	for key, value := range req.headers {
		httpReq.Header.Set(key, value)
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
	out := apiResponse{status: res.StatusCode, header: res.Header.Clone(), raw: raw}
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

// createRecord creates one record through the API and returns its payload.
func (h *harness) createRecord(tableID string, cellData map[string]any, tenant, user string) apiResponse {
	h.t.Helper()
	return h.post("/v1/tables/"+tableID+"/records", map[string]any{"data": cellData}, tenant, user)
}

// mustCreate creates one record and fails when the API rejects it.
func (h *harness) mustCreate(tableID string, cellData map[string]any, tenant, user string) apiResponse {
	h.t.Helper()
	res := h.createRecord(tableID, cellData, tenant, user)
	if res.status != http.StatusCreated {
		h.t.Fatalf("create record: status %d body %s", res.status, res.raw)
	}
	return res
}

var _ = fieldtype.Default
