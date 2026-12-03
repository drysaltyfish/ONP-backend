package records_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.Or(nil)

// recordingPublisher captures the broadcast payloads and can be made to fail.
// It replaces the collaboration fan-out through the published BindPublisher
// seam so a test can observe and break the publish step without a socket.
type recordingPublisher struct {
	mu     sync.Mutex
	events []records.Event
	// summaries captures the bulk-write summary frames: a restore publishes one
	// instead of replaying its suppressed operations cell by cell.
	summaries []records.TableChangedEvent
	fail      bool
	calls     int
}

func (p *recordingPublisher) Publish(_ context.Context, events []records.Event, _ records.BroadcastHints) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.fail {
		return errors.New("subscribers unavailable")
	}
	p.events = append(p.events, events...)
	return nil
}

// PublishTableChanged implements records.SummaryPublisher.
func (p *recordingPublisher) PublishTableChanged(_ context.Context, event records.TableChangedEvent) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail {
		return errors.New("subscribers unavailable")
	}
	p.summaries = append(p.summaries, event)
	return nil
}

// summaryList returns the summary frames published so far.
func (p *recordingPublisher) summaryList() []records.TableChangedEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]records.TableChangedEvent(nil), p.summaries...)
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
	p.summaries = nil
	p.calls = 0
}

// newRecordsService is the one construction call of the records package tests.
// testutil.Stack builds the complete graph, so the cases that need a partial or
// broken composition (the bare Nop publisher variant, a Deps missing one seam)
// go through this helper instead of adding a second assembly site.
// seam: 构造契约与 Nop publisher 用例要显式给出（或缺一个）接缝，完整 Stack 表达不了
func newRecordsService(d records.Deps) (*records.Service, error) { return records.New(d) }

// harness is a thin adapter over testutil.Stack: the Stack owns the database,
// the assembled service graph and the server. Only the records fixtures and
// assertions live here.
type harness struct {
	t         testing.TB
	pool      *pgxpool.Pool
	clock     *clock.Fixed
	records   *records.Service
	data      *data.Service
	policy    *policy.Service
	config    *configsvc.Service
	audit     *audit.Service
	jobs      *jobs.Service
	publisher *recordingPublisher
	ts        *httptest.Server
}

func newHarness(t testing.TB) *harness {
	t.Helper()
	clk := &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}
	stack := testutil.NewStackWith(t, testutil.StackOptions{Clock: clk, KeepAuditIdle: true})
	h := &harness{
		t: t, pool: stack.Pool, clock: clk,
		records: stack.Runtime.Records, data: stack.Runtime.Data,
		policy: stack.Runtime.Policy, config: stack.Runtime.Config,
		audit: stack.Runtime.Audit, jobs: stack.Runtime.Jobs,
		publisher: &recordingPublisher{}, ts: stack.Server,
	}
	// Observe the broadcast step: the production fan-out is replaced by a
	// recorder through the cycle-bound binding.
	stack.Runtime.Records.BindPublisher(h.publisher)
	return h
}

// failAudit makes every audit write fail (and then succeeds again) by hiding
// the append-only table: the production failure mode the audit slice uses.
func (h *harness) failAudit(fail bool) {
	h.t.Helper()
	var err error
	if fail {
		_, err = h.pool.Exec(context.Background(), "ALTER TABLE audit_logs RENAME TO audit_logs_failed")
	} else {
		_, err = h.pool.Exec(context.Background(), "ALTER TABLE audit_logs_failed RENAME TO audit_logs")
	}
	if err != nil {
		h.t.Fatalf("toggle audit failure: %v", err)
	}
}

// ctx builds a service-level request context for a tenant and user.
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

// errorStatus reads the status a conflict names in error.details, such as the
// terminal status job.not_cancellable reports for a job that already finished.
// str only reads top-level keys, so a dotted path through it is always empty.
func (r apiResponse) errorStatus() string {
	status, _ := r.details()["status"].(string)
	return status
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
		httpReq.Header.Set(testutil.HeaderTenant, req.tenant)
	}
	if req.user != "" {
		httpReq.Header.Set(testutil.HeaderUser, req.user)
	}
	if len(req.scopes) > 0 {
		httpReq.Header.Set(testutil.HeaderScopes, strings.Join(req.scopes, ","))
	}
	httpReq.Header.Set(testutil.HeaderRequest, "req-"+testIDs.New())
	for key, value := range req.headers {
		httpReq.Header.Set(key, value)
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
