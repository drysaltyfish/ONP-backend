package collab_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/bitnp/onp-backend/internal/views"
	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

var testIDs = idgen.Or(nil)

var jwtSecret = []byte("collab-test-secret-0123456789abcdef")

// syncBuffer is a goroutine-safe log sink so failures can show the server
// side of a protocol exchange.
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

// recordingAlert keeps the alerts raised by the channel so backpressure and
// broadcast gaps can be asserted.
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

func (a *recordingAlert) countSource(source string) int {
	n := 0
	for _, ev := range a.list() {
		if ev.Source == source {
			n++
		}
	}
	return n
}

type harness struct {
	t        testing.TB
	pool     *pgxpool.Pool
	clk      *clock.Fixed
	ids      idgen.Generator
	log      *slog.Logger
	audit    *audit.Service
	policy   *policy.Service
	data     *data.Service
	records  *records.Service
	query    *query.Service
	config   *configsvc.Service
	collab   *collab.Service
	identity *identity.Service
	views    *views.Service
	signer   *identity.Signer
	alert    *recordingAlert
	bs       *httptest.Server
	logs     *syncBuffer

	limits atomic.Pointer[collab.Limits]
}

func newHarness(t testing.TB) *harness { return newHarnessWith(t, harnessOptions{}) }

// harnessOptions carries the seams that shorten or stretch a timing of the
// channel for one test stack.
type harnessOptions struct {
	// textCompactUpdates and textCompactBytes put the CRDT compaction threshold
	// of spec D5.3 within reach of a test.
	textCompactUpdates int
	textCompactBytes   int64
	// gapFlush overrides the broadcast gap timer. A test that holds one publish
	// back must give the sequencer longer than the reordering window, so the
	// buffered tail is not declared lost.
	gapFlush time.Duration
}

// newHarnessText builds the same stack with a small CRDT compaction threshold, so
// a test can observe compaction without writing hundreds of operations.
func newHarnessText(t testing.TB, compactUpdates int, compactBytes int64) *harness {
	return newHarnessWith(t, harnessOptions{textCompactUpdates: compactUpdates, textCompactBytes: compactBytes})
}

func newHarnessWith(t testing.TB, opts harnessOptions) *harness {
	t.Helper()
	pool := testutil.Pool(t)
	clk := &clock.Fixed{T: time.Now().UTC().Truncate(time.Second).Add(-time.Hour)}
	ids := idgen.Or(nil)
	logBuf := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelError}))
	// seam: collab 豁免（spec D13/R5）：固定时钟/告警捕获/固定 signer 与连接生命周期，保留自定义 harness
	auditSvc, err := audit.New(audit.Deps{Pool: pool, Log: log, Clock: clk, IDs: ids})
	if err != nil {
		t.Fatalf("audit service: %v", err)
	}
	checkers := data.NewCheckers(pool)
	// seam: collab 豁免（spec D13/R5）：固定时钟/告警捕获/固定 signer 与连接生命周期，保留自定义 harness
	policySvc := policy.New(policy.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc, CacheTTL: 500 * time.Millisecond,
		Fields: checkers, Resources: checkers,
	})
	// seam: collab 豁免（spec D13/R5）：固定时钟/告警捕获/固定 signer 与连接生命周期，保留自定义 harness
	cfg := configsvc.New(configsvc.Deps{Pool: pool, Log: log, Clock: clk, Audit: auditSvc})
	// seam: collab 豁免（spec D13/R5）：固定时钟/告警捕获/固定 signer 与连接生命周期，保留自定义 harness
	// The custom harness builds the same declaration set as app.Build: the
	// field types are immutable, so nothing registers them later.
	registry := fieldtype.M1()
	// seam: collab 豁免（spec D13/R5）：固定时钟/告警捕获/固定 signer 与连接生命周期，保留自定义 harness
	dataSvc, err := data.New(data.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc, Policy: policySvc, Config: cfg,
		Registry: registry,
	})
	if err != nil {
		t.Fatalf("data service: %v", err)
	}
	alert := &recordingAlert{}
	// seam: collab 豁免（spec D13/R5）：固定时钟/告警捕获/固定 signer 与连接生命周期，保留自定义 harness
	recordsSvc, err := records.New(records.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc, Alert: alert,
		Policy: policySvc, Config: cfg, Tables: dataSvc, Registry: registry,
		// This hand-assembled graph exercises collaboration only, so the three
		// acyclic seams are explicit no-ops instead of nil (ticket 08).
		Relations: collabNoRelations{}, Jobs: collabNoJobs{}, Search: collabNoSearch{},
	})
	if err != nil {
		t.Fatalf("records service: %v", err)
	}
	recordsSvc.BindFieldValidator(collabNoValidator{})
	// seam: collab 豁免（spec D13/R5）：固定时钟/告警捕获/固定 signer 与连接生命周期，保留自定义 harness
	querySvc, err := query.New(query.Deps{
		Pool: pool, Log: log, Config: cfg, Records: recordsSvc, Registry: registry,
		CursorSecret: []byte("collab-test-cursor-secret-0123456789"),
	})
	if err != nil {
		t.Fatalf("query service: %v", err)
	}
	signer, err := identity.NewSigner(jwtSecret)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	signer.SetClock(func() time.Time { return clk.Now() })
	// seam: collab 豁免（spec D13/R5）：固定时钟/告警捕获/固定 signer 与连接生命周期，保留自定义 harness
	ident := identity.New(identity.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Signer: signer,
	})
	// seam: 视图配置协同（spec D2.9）：view_op 广播与可见性过滤需要真实 views 服务，Stack 不暴露 collab 接缝
	viewsSvc, err := views.New(views.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Audit: auditSvc,
		Policy: policySvc, Config: cfg, Records: querySvc, Registry: registry,
	})
	if err != nil {
		t.Fatalf("views service: %v", err)
	}
	h := &harness{
		t: t, pool: pool, clk: clk, ids: ids, log: log, audit: auditSvc, policy: policySvc,
		data: dataSvc, records: recordsSvc, query: querySvc, config: cfg,
		identity: ident, signer: signer, alert: alert, logs: logBuf, views: viewsSvc,
	}
	// seam: collab 豁免（spec D13/R5）：固定时钟/告警捕获/固定 signer 与连接生命周期，保留自定义 harness
	cs := collab.New(collab.Deps{
		Pool: pool, Log: log, Clock: clk, IDs: ids, Config: cfg, Tables: dataSvc,
		Record: recordsSvc, Query: querySvc, Auth: ident.Authenticator(), Alert: h.alert,
		TextCompactUpdates: opts.textCompactUpdates, TextCompactBytes: opts.textCompactBytes,
		GapFlush: opts.gapFlush,
		LimitsOverride: func(string) (collab.Limits, bool) {
			v := h.limits.Load()
			if v == nil {
				return collab.Limits{}, false
			}
			return *v, true
		},
	})
	h.collab = cs
	recordsSvc.BindPublisher(cs)
	// The composition root wires the view configuration channel; this harness
	// repeats that seam because it assembles the slices itself (ticket 12).
	cs.SetViewAccess(func(ctx context.Context, tenantID, userID string, ev collab.ViewEvent) bool {
		return viewsSvc.CanReceiveView(ctx, tenantID, userID, ev.TableID, ev.ViewID, views.Audience{
			Visibility: views.Visibility(ev.Audience.Visibility), CreatedBy: ev.Audience.CreatedBy,
			Users: ev.Audience.Users, Groups: ev.Audience.Groups,
		})
	})
	viewsSvc.SetEventSink(harnessViewSink{collab: cs})
	h.bs = httptest.NewServer(h.router())
	t.Cleanup(func() {
		h.bs.Close()
		cs.Close()
	})
	return h
}

// harnessViewSink is the composition-root adapter of the view configuration
// channel (ticket 12): the harness assembles the slices itself, so it repeats
// the adapter internal/app installs for the production graph.
type harnessViewSink struct{ collab *collab.Service }

func (s harnessViewSink) PublishViewEvent(ctx context.Context, ev views.ViewEvent) error {
	return s.collab.PublishViewEvent(ctx, collab.ViewEvent{
		Kind: string(ev.Kind), ViewID: ev.ViewID, TableID: ev.TableID,
		Version: ev.Version, Config: ev.Config, ActorID: ev.ActorID, At: ev.At,
		Audience: collab.ViewAudience{
			Visibility: string(ev.Audience.Visibility), CreatedBy: ev.Audience.CreatedBy,
			Users: ev.Audience.Users, Groups: ev.Audience.Groups,
		},
	})
}

// setLimits installs an injected limits snapshot for new connections.
func (h *harness) setLimits(l collab.Limits) { h.limits.Store(&l) }

// clearLimits returns to the configuration-driven limits.
func (h *harness) clearLimits() { h.limits.Store(nil) }

func (h *harness) router() http.Handler {
	r := chi.NewRouter()
	r.Route("/v1", func(v1 chi.Router) {
		v1.Use(h.authMiddleware())
		httpx.Mount(v1, h.data.Routes())
		httpx.Mount(v1, h.records.Routes())
		httpx.Mount(v1, h.views.Routes())
		httpx.Mount(v1, h.collab.Routes())
	})
	return r
}

// authMiddleware mirrors the production wiring: bearer tokens authenticate the
// REST endpoints, while /v1/collab authenticates itself during the handshake
// (a browser cannot set the Authorization header on a WebSocket handshake).
func (h *harness) authMiddleware() func(http.Handler) http.Handler {
	authenticator := h.identity.Authenticator()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/collab" {
				next.ServeHTTP(w, r)
				return
			}
			token := ""
			if header := r.Header.Get("Authorization"); strings.HasPrefix(header, "Bearer ") {
				token = strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
			}
			if token == "" {
				errs.Write(w, r, errs.Unauthorized("auth.token_missing", "missing bearer token"))
				return
			}
			principal, err := authenticator.Authenticate(r.Context(), token)
			if err != nil {
				errs.Write(w, r, err)
				return
			}
			ctx := reqctx.WithUserID(r.Context(), principal.UserID)
			ctx = reqctx.WithTenantID(ctx, principal.TenantID)
			ctx = reqctx.WithScopes(ctx, principal.Scopes)
			ctx = reqctx.WithAuthEpoch(ctx, principal.AuthEpoch)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// --- fixtures ---

func (h *harness) tenant(name string) string {
	h.t.Helper()
	id := testIDs.New()
	now := h.clk.Now()
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO tenants (id, name, status, created_at, updated_at) VALUES ($1,$2,'active',$3,$3)",
		id, name, now); err != nil {
		h.t.Fatalf("create tenant: %v", err)
	}
	return id
}

func (h *harness) user(tenantID, username string) string {
	h.t.Helper()
	id := testIDs.New()
	now := h.clk.Now()
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO users (id, tenant_id, username, email, status, password_hash, scopes, auth_epoch, created_at, updated_at) "+
			"VALUES ($1,$2,$3,$4,'active','x',$5,0,$6,$6)",
		id, tenantID, username, username+"-"+id+"@example.test", []string{}, now); err != nil {
		h.t.Fatalf("create user: %v", err)
	}
	return id
}

// token mints an access token for one user.
func (h *harness) token(tenantID, userID string) string {
	h.t.Helper()
	tid := tenantID
	token, _, err := h.signer.Sign(userID, &tid, nil, 0, h.clk.Now())
	if err != nil {
		h.t.Fatalf("sign token: %v", err)
	}
	return token
}

// newApp creates an application and returns its default table.
func (h *harness) newApp(tenantID, userID, name string) (string, string) {
	h.t.Helper()
	ctx := h.ctx(tenantID, userID)
	app, err := h.data.CreateApp(ctx, data.AppInput{Name: name})
	if err != nil {
		h.t.Fatalf("create app: %v", err)
	}
	tables, err := h.data.ListTables(ctx, app.ID)
	if err != nil {
		h.t.Fatalf("list tables: %v", err)
	}
	if len(tables) != 1 {
		h.t.Fatalf("default table: got %d", len(tables))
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

// bindTableRole grants one user a role on one table and returns the role plus
// the binding id so a test can revoke it again.
func (h *harness) bindTableRole(tenantID, adminID, appID, tableID, userID string, permissions map[string][]string) (policy.Role, string) {
	h.t.Helper()
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, adminID)
	ctx = reqctx.WithRequestID(ctx, "req-"+testIDs.New())
	role, err := h.policy.CreateRole(ctx, appID, policy.RoleInput{
		Name: "collab-" + testIDs.New()[:8], Permissions: permissions,
	})
	if err != nil {
		h.t.Fatalf("create role: %v", err)
	}
	binding, err := h.policy.CreateBinding(ctx, appID, policy.RoleBinding{
		RoleID: role.ID, PrincipalType: policy.PrincipalUser, PrincipalID: userID,
		ResourceType: policy.BindTable, ResourceID: tableID,
	})
	if err != nil {
		h.t.Fatalf("create binding: %v", err)
	}
	return role, binding.ID
}

// bindScopedRole grants a role with a row predicate and field overrides.
func (h *harness) bindScopedRole(tenantID, adminID, appID, tableID, userID string,
	permissions map[string][]string, predicate map[string]any, fieldPerms map[string]any) (policy.Role, string) {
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
		h.t.Fatalf("create scoped role: %v", err)
	}
	binding, err := h.policy.CreateBinding(ctx, appID, policy.RoleBinding{
		RoleID: role.ID, PrincipalType: policy.PrincipalUser, PrincipalID: userID,
		ResourceType: policy.BindTable, ResourceID: tableID,
	})
	if err != nil {
		h.t.Fatalf("create scoped binding: %v", err)
	}
	return role, binding.ID
}

// notifyAuthzChanged simulates the bus delivering an authorization change.
func (h *harness) notifyAuthzChanged(tenantID string, userIDs ...string) {
	h.t.Helper()
	subjects := make([]ports.Subject, 0, len(userIDs))
	for _, id := range userIDs {
		subjects = append(subjects, ports.Subject{Type: "user", ID: id})
	}
	ev := ports.Event{Kind: "authz.changed", TenantID: tenantID, Subjects: subjects, At: h.clk.Now()}
	h.policy.OnEvent(context.Background(), ev)
	h.collab.OnEvent(context.Background(), ev)
}

// unbind removes a role binding so a revocation can be simulated.
func (h *harness) unbind(tenantID, adminID, appID, bindingID string) {
	h.t.Helper()
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, adminID)
	ctx = reqctx.WithRequestID(ctx, "req-"+testIDs.New())
	if err := h.policy.DeleteBinding(ctx, appID, bindingID); err != nil {
		h.t.Fatalf("delete binding: %v", err)
	}
}

// appOfTable returns the application a table belongs to.
func (h *harness) appOfTable(tableID string) string {
	h.t.Helper()
	var appID string
	if err := h.pool.QueryRow(context.Background(), "SELECT app_id FROM tables WHERE id=$1", tableID).Scan(&appID); err != nil {
		h.t.Fatalf("read app of table: %v", err)
	}
	return appID
}

func (h *harness) ctx(tenantID, userID string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, userID)
	ctx = reqctx.WithRequestID(ctx, "req-"+testIDs.New())
	return ctx
}

// --- REST and SQL helpers ---

type apiResponse struct {
	status int
	body   map[string]any
	raw    []byte
}

func (r apiResponse) str(key string) string {
	v, _ := r.body[key].(string)
	return v
}

func (r apiResponse) number(key string) int64 {
	v, _ := r.body[key].(float64)
	return int64(v)
}

func (h *harness) rest(method, path string, body any, token string) apiResponse {
	h.t.Helper()
	res, err := h.restRaw(method, path, body, token)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	return res
}

func (h *harness) restRaw(method, path string, body any, token string) (apiResponse, error) {
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return apiResponse{}, err
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, h.bs.URL+path, reader)
	if err != nil {
		return apiResponse{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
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

// createRecord creates one record through the REST write path.
func (h *harness) createRecord(tableID string, cellData map[string]any, token string) string {
	h.t.Helper()
	res := h.rest(http.MethodPost, "/v1/tables/"+tableID+"/records", map[string]any{"data": cellData}, token)
	if res.status != http.StatusCreated {
		h.t.Fatalf("create record: status %d body %s", res.status, res.raw)
	}
	id := res.str("id")
	if id == "" {
		h.t.Fatalf("create record: no id in %s", res.raw)
	}
	return id
}

func (h *harness) recordData(recordID string) map[string]any {
	h.t.Helper()
	var raw []byte
	if err := h.pool.QueryRow(context.Background(), "SELECT data FROM records WHERE id=$1", recordID).Scan(&raw); err != nil {
		h.t.Fatalf("read record: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		h.t.Fatalf("decode record: %v", err)
	}
	return decoded
}

func (h *harness) recordVersion(recordID string) int64 {
	h.t.Helper()
	var version int64
	if err := h.pool.QueryRow(context.Background(), "SELECT version FROM records WHERE id=$1", recordID).Scan(&version); err != nil {
		h.t.Fatalf("read version: %v", err)
	}
	return version
}

func (h *harness) countRows(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		h.t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func (h *harness) tableSeq(tableID string) int64 {
	h.t.Helper()
	var seq int64
	if err := h.pool.QueryRow(context.Background(), "SELECT seq FROM tables WHERE id=$1", tableID).Scan(&seq); err != nil {
		h.t.Fatalf("read table seq: %v", err)
	}
	return seq
}

func (h *harness) countOperations(tableID string) int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM operations WHERE table_id=$1", tableID).Scan(&n); err != nil {
		h.t.Fatalf("count operations: %v", err)
	}
	return n
}

func (h *harness) operationSeqs(tableID string) []int64 {
	h.t.Helper()
	rows, err := h.pool.Query(context.Background(),
		"SELECT seq FROM operations WHERE table_id=$1 ORDER BY seq", tableID)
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

func (h *harness) operationBroadcastStatus(tableID string) []string {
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

// auditPreviousValues returns the recorded previous values of record.update
// audit entries of one table (the overwritten values ticket 10 must keep).
func (h *harness) auditPreviousValues(tableID string) []string {
	h.t.Helper()
	rows, err := h.pool.Query(context.Background(),
		"SELECT COALESCE(before_summary->>'previous_value','') FROM audit_logs "+
			"WHERE action='record.update' AND after_summary->>'table_id'=$1 ORDER BY created_at, id", tableID)
	if err != nil {
		h.t.Fatalf("read audit: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			h.t.Fatalf("scan audit: %v", err)
		}
		out = append(out, value)
	}
	return out
}

// --- WebSocket client ---

type client struct {
	t    testing.TB
	conn *websocket.Conn
	mu   sync.Mutex
	all  []map[string]any
}

// dial opens one collaboration connection with a token and waits for hello.
func (h *harness) dial(tableID, token string) *client {
	h.t.Helper()
	c, err := h.dialRaw(tableID, token)
	if err != nil {
		h.t.Fatalf("dial: %v", err)
	}
	return c
}

// dialRaw opens a collaboration connection without asserting the handshake
// outcome, so the rejection matrix can be tested.
func (h *harness) dialRaw(tableID, token string) (*client, error) {
	h.t.Helper()
	url := "ws" + strings.TrimPrefix(h.bs.URL, "http") + "/v1/collab?table_id=" + tableID
	if token != "" {
		url += "&access_token=" + token
	}
	conn, res, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		if res == nil {
			return nil, err
		}
		rejected := &handshakeRejected{status: res.StatusCode, retryAfter: res.Header.Get("Retry-After"), body: err}
		if raw, rerr := io.ReadAll(res.Body); rerr == nil {
			var envelope struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(raw, &envelope) == nil {
				rejected.code = envelope.Error.Code
				rejected.message = envelope.Error.Message
			}
		}
		return nil, rejected
	}
	c := &client{t: h.t, conn: conn}
	h.t.Cleanup(func() { _ = conn.Close() })
	return c, nil
}

// handshakeRejected is a failed handshake with the HTTP details.
type handshakeRejected struct {
	status     int
	retryAfter string
	code       string
	message    string
	body       error
}

func (e *handshakeRejected) Error() string {
	return "handshake rejected: " + e.body.Error()
}

// hello waits for the first frame and asserts it is hello.
func (c *client) hello(d time.Duration) frame {
	c.t.Helper()
	f := c.waitFor(collab.FrameHello, d)
	if f.str("table_id") == "" || f.str("session_id") == "" {
		c.t.Fatalf("hello = %+v", f.body)
	}
	return f
}

func (c *client) send(v any) {
	c.t.Helper()
	payload, err := json.Marshal(v)
	if err != nil {
		c.t.Fatalf("encode frame: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		c.t.Fatalf("write frame: %v", err)
	}
}

// next reads one frame, transparently answering the server's pings.
func (c *client) next(d time.Duration) (frame, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(d))
	for {
		_, payload, err := c.conn.ReadMessage()
		if err != nil {
			return frame{}, err
		}
		var decoded map[string]any
		if err := json.Unmarshal(payload, &decoded); err != nil {
			continue
		}
		c.mu.Lock()
		c.all = append(c.all, decoded)
		c.mu.Unlock()
		return frame{body: decoded}, nil
	}
}

// waitFor reads frames until one of the wanted type arrives. Transient frames
// (presence, cursor) are recorded and skipped.
func (c *client) waitFor(typ string, d time.Duration) frame {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("timed out waiting for %q; frames so far: %v", typ, c.frames())
		}
		f, err := c.next(left)
		if err != nil {
			c.t.Fatalf("waiting for %q: %v (frames so far: %v)", typ, err, c.frames())
		}
		if f.str("type") == typ {
			return f
		}
		if f.str("type") == collab.FramePresence || f.str("type") == collab.FrameCursor {
			continue
		}
		c.t.Fatalf("waiting for %q, got %+v (frames so far: %v)", typ, f.body, c.frames())
	}
}

// waitOp reads frames until the op_applied of one client operation id
// arrives. Other subscribers' frames and transients are skipped.
func (c *client) waitOp(opID string, d time.Duration) frame {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("timed out waiting for op %q; frames so far: %v", opID, c.frames())
		}
		f, err := c.next(left)
		if err != nil {
			c.t.Fatalf("waiting for op %q: %v (frames: %v)", opID, err, c.frames())
		}
		if f.str("type") != collab.FrameOpApplied || f.str("op_id") != opID {
			continue
		}
		return f
	}
}

// waitSkipping waits for a frame of the wanted type while ignoring the given
// frame types (a broadcast can overtake a snapshot frame).
func (c *client) waitSkipping(typ string, d time.Duration, skip ...string) frame {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("timed out waiting for %q; frames so far: %v", typ, c.frames())
		}
		f, err := c.next(left)
		if err != nil {
			c.t.Fatalf("waiting for %q: %v (frames: %v)", typ, err, c.frames())
		}
		if f.str("type") == typ {
			return f
		}
		ignored := false
		for _, s := range skip {
			if f.str("type") == s {
				ignored = true
				break
			}
		}
		if !ignored {
			c.t.Fatalf("waiting for %q, got %+v", typ, f.body)
		}
	}
}

// waitAny reads the next non-transient frame of any type.
func (c *client) waitAny(d time.Duration) frame {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("timed out waiting for a frame")
		}
		f, err := c.next(left)
		if err != nil {
			c.t.Fatalf("waiting for a frame: %v", err)
		}
		if f.str("type") == collab.FramePresence || f.str("type") == collab.FrameCursor {
			continue
		}
		return f
	}
}

// waitPresence waits for a presence frame that satisfies pred.
func (c *client) waitPresence(d time.Duration, pred func(map[string]any) bool) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("timed out waiting for presence")
		}
		f, err := c.next(left)
		if err != nil {
			c.t.Fatalf("waiting for presence: %v", err)
		}
		body := f.body
		if f.str("type") != collab.FramePresence {
			continue
		}
		if pred == nil || pred(body) {
			return body
		}
	}
}

// waitClose reads until the connection closes, returning the close code.
func (c *client) waitClose(d time.Duration) int {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(d))
	for {
		_, _, err := c.conn.ReadMessage()
		if err == nil {
			continue
		}
		var ce *websocket.CloseError
		if errors.As(err, &ce) {
			return ce.Code
		}
		return -1
	}
}

// frames returns every frame the client observed, for failure messages.
func (c *client) frames() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.all...)
}

func (c *client) closeNow() { _ = c.conn.Close() }

// shrinkReadBuffer makes this client's TCP window small so a test can stall its
// consumer and observe the server-side outbound queue.
func (c *client) shrinkReadBuffer(size int) {
	if tcp, ok := c.conn.UnderlyingConn().(*net.TCPConn); ok {
		_ = tcp.SetReadBuffer(size)
	}
}

// frame is one decoded protocol frame.
type frame struct{ body map[string]any }

func (f frame) str(key string) string {
	v, _ := f.body[key].(string)
	return v
}

func (f frame) number(key string) int64 {
	v, _ := f.body[key].(float64)
	return int64(v)
}

func (f frame) boolean(key string) bool {
	v, _ := f.body[key].(bool)
	return v
}

func (f frame) obj(key string) map[string]any {
	v, _ := f.body[key].(map[string]any)
	return v
}

func (f frame) list(key string) []any {
	v, _ := f.body[key].([]any)
	return v
}

// The three acyclic record seams are explicit no-ops here (ticket 08): this
// harness hand-assembles the collaboration graph, which exercises neither
// relation derivation, nor the job framework, nor the search index. Leaving the
// seams nil would make the record service refuse construction.
type collabNoRelations struct{}

func (collabNoRelations) Prepare(context.Context, data.Table, []data.Field) (records.RelationMaintenance, error) {
	return nil, nil
}

type collabNoJobs struct{}

func (collabNoJobs) Submit(context.Context, jobs.SubmitInput) (jobs.Job, error) {
	return jobs.Job{}, errors.New("collab harness: no job framework")
}

type collabNoSearch struct{}

func (collabNoSearch) IndexRecord(context.Context, db.Querier, string, string, []data.Field, map[string]any, time.Time) error {
	return nil
}

func (collabNoSearch) DropRecord(context.Context, db.Querier, string, string) error { return nil }

type collabNoValidator struct{}

func (collabNoValidator) Prepare(context.Context, data.Table, []data.Field) (records.FieldValueCheck, error) {
	return nil, nil
}
