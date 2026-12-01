package search_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.Or(nil)

// syncBuffer keeps the structured log lines of one test.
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

// harness is one assembled application plus the fixtures of a search table. The
// stack is the production graph (app.Build) served by the production middleware
// chain, so every search test observes the real route, the real write path and
// the real read path.
type harness struct {
	t     testing.TB
	stack *testutil.Stack
	pool  *pgxpool.Pool
	clock *clock.Fixed
	logs  *syncBuffer

	tenant string
	admin  string
	app    string
	table  string

	// Field IDs of the fixture table. title is the primary field every table
	// carries; notes and secret are the text fields the tests search.
	title  string
	notes  string
	secret string
	phone  string
}

func newHarness(t *testing.T) *harness { return newHarnessTB(t) }

// newHarnessTB is the same fixture for a benchmark, which has no *testing.T.
func newHarnessTB(t testing.TB) *harness {
	t.Helper()
	clk := &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	stack := testutil.NewStackWith(t, testutil.StackOptions{Clock: clk, Log: log})
	seed := stack.Seed()
	tenant := seed.Tenant()
	app := tenant.App()
	tableRef := app.NewTable()
	notes := tableRef.Field(testutil.FieldSpec{Name: "notes"})
	secret := tableRef.Field(testutil.FieldSpec{Name: "secret"})
	phone := tableRef.Field(testutil.FieldSpec{Name: "contact", Type: fieldtype.Phone})
	tableID := tableRef.TableID()
	h := &harness{
		t: t, stack: stack, pool: stack.Pool, clock: clk, logs: logs,
		tenant: tenant.TenantID, admin: tenant.UserID, app: app.AppID, table: tableID,
		notes: notes.FieldID, secret: secret.FieldID, phone: phone.FieldID,
	}
	h.title = h.fieldID(t, stack, tableID, data.PrimaryFieldName)
	return h
}

// fieldID resolves one field of a materialized table.
func (h *harness) fieldID(t testing.TB, stack *testutil.Stack, tableID, name string) string {
	t.Helper()
	var id string
	if err := stack.Pool.QueryRow(context.Background(),
		"SELECT id FROM fields WHERE table_id=$1 AND name=$2 AND deleted_at IS NULL", tableID, name).Scan(&id); err != nil {
		t.Fatalf("resolve field %q: %v", name, err)
	}
	return id
}

// ctx builds a service context for one user of the fixture tenant.
func (h *harness) ctx(userID string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), h.tenant)
	ctx = reqctx.WithUserID(ctx, userID)
	return reqctx.WithRequestID(ctx, "req-"+testIDs.New())
}

// record writes one record through the production write path as the tenant
// administrator.
func (h *harness) record(values map[string]any) records.Record {
	h.t.Helper()
	record, err := h.stack.Runtime.Records.CreateRecord(h.ctx(h.admin), h.table, records.RecordWrite{Data: h.dataOf(values)})
	if err != nil {
		h.t.Fatalf("create record: %v", err)
	}
	return record
}

// recordAs writes one record as another caller, so a row predicate on the
// creator can be exercised.
func (h *harness) recordAs(userID string, values map[string]any) records.Record {
	h.t.Helper()
	record, err := h.stack.Runtime.Records.CreateRecord(h.ctx(userID), h.table, records.RecordWrite{Data: h.dataOf(values)})
	if err != nil {
		h.t.Fatalf("create record as %s: %v", userID, err)
	}
	return record
}

// dataOf maps fixture field names onto field IDs.
func (h *harness) dataOf(values map[string]any) map[string]any {
	out := make(map[string]any, len(values))
	for name, value := range values {
		switch name {
		case "title":
			out[h.title] = value
		case "notes":
			out[h.notes] = value
		case "secret":
			out[h.secret] = value
		case "contact":
			out[h.phone] = value
		default:
			h.t.Fatalf("unknown fixture field %q", name)
		}
	}
	return out
}

// user creates one tenant user directly: the identity API requires a tenant
// administrator password flow that a fixture does not need.
func (h *harness) user(username string) string {
	h.t.Helper()
	id := testIDs.New()
	now := h.clock.Now()
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO users (id, tenant_id, username, email, status, password_hash, scopes, auth_epoch, created_at, updated_at) "+
			"VALUES ($1,$2,$3,$4,'active','x','{}',0,$5,$5)",
		id, h.tenant, username+"-"+id, username+"-"+id+"@example.test", now); err != nil {
		h.t.Fatalf("create user %s: %v", username, err)
	}
	return id
}

// scopedRole binds a role to one user on the fixture table.
func (h *harness) scopedRole(userID string, permissions map[string][]string, predicate map[string]any, fieldPerms map[string]any) {
	h.t.Helper()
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
			h.t.Fatalf("marshal field permissions: %v", err)
		}
		in.FieldPerms = raw
	}
	role, err := h.stack.Runtime.Policy.CreateRole(h.ctx(h.admin), h.app, in)
	if err != nil {
		h.t.Fatalf("create role: %v", err)
	}
	if _, err := h.stack.Runtime.Policy.CreateBinding(h.ctx(h.admin), h.app, policy.RoleBinding{
		RoleID: role.ID, PrincipalType: policy.PrincipalUser, PrincipalID: userID,
		ResourceType: policy.BindTable, ResourceID: h.table,
	}); err != nil {
		h.t.Fatalf("create binding: %v", err)
	}
}

// createdByField is the system field a row predicate can scope on.
func (h *harness) createdByField() string {
	h.t.Helper()
	var id string
	if err := h.pool.QueryRow(context.Background(),
		"SELECT id FROM fields WHERE table_id=$1 AND type='created_by' AND deleted_at IS NULL", h.table).Scan(&id); err != nil {
		h.t.Fatalf("resolve the created_by field: %v", err)
	}
	return id
}

// --- HTTP ---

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

type apiRequest struct {
	method  string
	path    string
	body    any
	user    string
	scopes  string
	headers map[string]string
}

func (h *harness) do(req apiRequest) apiResponse {
	h.t.Helper()
	var reader io.Reader
	if req.body != nil {
		payload, err := json.Marshal(req.body)
		if err != nil {
			h.t.Fatalf("encode request body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	httpReq, err := http.NewRequest(req.method, h.stack.Server.URL+req.path, reader)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	if req.body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq.Header.Set(testutil.HeaderTenant, h.tenant)
	if req.user != "" {
		httpReq.Header.Set(testutil.HeaderUser, req.user)
	}
	scopes := req.scopes
	if scopes == "" {
		scopes = "tenant_admin"
	}
	httpReq.Header.Set(testutil.HeaderScopes, scopes)
	for key, value := range req.headers {
		httpReq.Header.Set(key, value)
	}
	res, err := h.stack.Client().Do(httpReq)
	if err != nil {
		h.t.Fatalf("%s %s: %v", req.method, req.path, err)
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

// search calls the search endpoint as one user.
func (h *harness) search(query string, user string, fields ...string) apiResponse {
	h.t.Helper()
	return h.searchLimit(query, user, 0, fields...)
}

// searchLimit calls the search endpoint with an explicit page size.
func (h *harness) searchLimit(query, user string, limit int, fields ...string) apiResponse {
	h.t.Helper()
	params := url.Values{}
	if query != "" {
		params.Set("q", query)
	}
	for _, fieldID := range fields {
		params.Add("fields", fieldID)
	}
	if limit > 0 {
		params.Set("limit", strconv.Itoa(limit))
	}
	path := "/v1/tables/" + h.table + "/records:search"
	if encoded := params.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return h.do(apiRequest{method: http.MethodGet, path: path, user: user})
}

// recordIDs lists the item IDs of one search response.
func recordIDs(res apiResponse) []string {
	items, _ := res.body["items"].([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		record, _ := item.(map[string]any)
		id, _ := record["id"].(string)
		out = append(out, id)
	}
	return out
}

// fragmentsOf returns the highlight fragments of one field of one record.
func fragmentsOf(res apiResponse, recordID, fieldID string) []string {
	highlights, _ := res.body["highlights"].(map[string]any)
	record, _ := highlights[recordID].(map[string]any)
	values, _ := record[fieldID].([]any)
	out := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// dataOfRecord is the trimmed cell map of one record of a response.
func dataOfRecord(record map[string]any) map[string]any {
	cells, _ := record["data"].(map[string]any)
	return cells
}
