package audit_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// apiPrincipals maps the token label a test passes to do into the testing
// credential the stack bridge turns into a principal. The platform caller
// carries a tenant id only because the bridge requires one to authenticate;
// the audit handlers authorize the platform scope and ignore its tenant.
var apiPrincipals = map[string]struct{ tenant, user, scopes string }{
	"platform": {tenant: "tenant-a", user: "admin-platform", scopes: "platform_admin"},
	"tenant-a": {tenant: "tenant-a", user: "admin-a", scopes: "tenant_admin"},
	"tenant-b": {tenant: "tenant-b", user: "admin-b", scopes: "tenant_admin"},
	"member":   {tenant: "tenant-a", user: "member-1", scopes: "member"},
}

type apiHarness struct {
	t     *testing.T
	pool  *pgxpool.Pool
	svc   *audit.Service
	clock *clock.Fixed
	ts    *httptest.Server
	logs  *safeBuffer
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newAPIHarness(t *testing.T, options ...func(*audit.Deps)) *apiHarness {
	t.Helper()
	clk := &clock.Fixed{T: time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)}
	logs := &safeBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	stack := testutil.NewStackWith(t, testutil.StackOptions{Clock: clk, Log: log, KeepAuditIdle: true})
	h := &apiHarness{t: t, pool: stack.Pool, svc: stack.Runtime.Audit, clock: clk, ts: stack.Server, logs: logs}
	if len(options) > 0 {
		h.useServiceVariant(options...)
	}
	return h
}

// useServiceVariant serves an audit service built with non-default Deps over
// the same database: the export caps are construction-time options that
// app.Build does not expose.
func (h *apiHarness) useServiceVariant(options ...func(*audit.Deps)) {
	h.t.Helper()
	deps := audit.Deps{Pool: h.pool, Clock: h.clock,
		Log: slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	for _, option := range options {
		option(&deps)
	}
	// seam: audit 变体服务器：导出上限/告警队列是 audit.Deps 构造期选项
	svc, err := audit.New(deps)
	if err != nil {
		h.t.Fatalf("audit.New: %v", err)
	}
	h.t.Cleanup(svc.Close)
	r := chi.NewRouter()
	r.Route("/v1", func(v1 chi.Router) {
		v1.Use(fixedCaller("tenant-a", "admin-a", "tenant_admin"))
		httpx.Mount(v1, svc.Routes())
	})
	ts := httptest.NewServer(r)
	h.t.Cleanup(ts.Close)
	h.svc, h.ts = svc, ts
}

// fixedCaller injects the caller of a variant server; the assembled stack
// authenticates from the X-Test-* headers through the production middleware.
func fixedCaller(tenantID, userID string, scopes ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := reqctx.WithTenantID(r.Context(), tenantID)
			ctx = reqctx.WithUserID(ctx, userID)
			ctx = reqctx.WithScopes(ctx, scopes)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

type apiResult struct {
	status int
	header http.Header
	body   []byte
}

func (h *apiHarness) do(method, path, token string) apiResult {
	h.t.Helper()
	req, err := http.NewRequest(method, h.ts.URL+path, nil)
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	if principal, ok := apiPrincipals[token]; ok {
		req.Header.Set(testutil.HeaderTenant, principal.tenant)
		req.Header.Set(testutil.HeaderUser, principal.user)
		req.Header.Set(testutil.HeaderScopes, principal.scopes)
	}
	resp, err := h.ts.Client().Do(req)
	if err != nil {
		h.t.Fatalf("request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read body: %v", err)
	}
	return apiResult{status: resp.StatusCode, header: resp.Header, body: body}
}

func (r apiResult) json(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(r.body, &out); err != nil {
		t.Fatalf("decode json (%s): %v", r.body, err)
	}
	return out
}

func (r apiResult) code(t *testing.T) string {
	t.Helper()
	envelope, _ := r.json(t)["error"].(map[string]any)
	code, _ := envelope["code"].(string)
	return code
}

func (h *apiHarness) seed(events ...ports.AuditEvent) {
	h.t.Helper()
	ctx := context.Background()
	for _, ev := range events {
		tx, err := h.pool.Begin(ctx)
		if err != nil {
			h.t.Fatalf("begin: %v", err)
		}
		if ev.TenantID == "" {
			ev.TenantID = "tenant-a"
		}
		if err := h.svc.Record(ctx, tx, ev); err != nil {
			_ = tx.Rollback(ctx)
			h.t.Fatalf("seed audit: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			h.t.Fatalf("commit seed: %v", err)
		}
	}
}

func TestHTTPAuditListShapeAndFilters(t *testing.T) {
	h := newAPIHarness(t)
	h.seed(
		ports.AuditEvent{TenantID: "tenant-a", ActorID: "u1", Action: "group.create", ResourceType: "group",
			ResourceID: "g1", RequestID: "req-1", After: map[string]any{"name": "ops"}},
		ports.AuditEvent{TenantID: "tenant-a", ActorID: "u2", Action: "user.update", ResourceType: "user",
			ResourceID: "u2", At: h.clock.Now().Add(-time.Hour)},
		ports.AuditEvent{TenantID: "tenant-b", ActorID: "u3", Action: "group.create", ResourceType: "group",
			ResourceID: "g3"},
	)

	res := h.do(http.MethodGet, "/v1/admin/audit?limit=10&offset=0", "platform")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	body := res.json(t)
	items, ok := body["items"].([]any)
	if !ok || len(items) != 3 {
		t.Fatalf("items = %#v", body["items"])
	}
	if total, _ := body["total"].(float64); total != 3 {
		t.Fatalf("total = %v, want 3", body["total"])
	}
	first, _ := items[0].(map[string]any)
	for _, field := range []string{"id", "tenant_id", "actor_id", "action", "resource_type", "resource_id", "before", "after", "request_id", "at"} {
		if _, exists := first[field]; !exists {
			t.Fatalf("audit item is missing %q: %#v", field, first)
		}
	}

	res = h.do(http.MethodGet, "/v1/admin/audit?actor_id=u1&action=group.create&offset=0", "platform")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	if items, _ := res.json(t)["items"].([]any); len(items) != 1 {
		t.Fatalf("filtered items = %d, want 1", len(items))
	}

	res = h.do(http.MethodGet, "/v1/admin/audit?from=yesterday", "platform")
	if res.status != http.StatusUnprocessableEntity || res.code(t) != "validation.invalid" {
		t.Fatalf("invalid from: status=%d code=%q body=%s", res.status, res.code(t), res.body)
	}

	res = h.do(http.MethodGet, "/v1/admin/audit?offset=0&cursor=abc", "platform")
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("offset+cursor status = %d body=%s", res.status, res.body)
	}

	res = h.do(http.MethodGet, "/v1/admin/audit?cursor=not-a-cursor", "platform")
	if res.status != http.StatusUnprocessableEntity || res.code(t) != "validation.invalid" {
		t.Fatalf("bad cursor: status=%d code=%q", res.status, res.code(t))
	}

	res = h.do(http.MethodGet, "/v1/admin/audit", "member")
	if res.status != http.StatusForbidden || res.code(t) != "scope.insufficient" {
		t.Fatalf("member status=%d code=%q", res.status, res.code(t))
	}
}

func TestHTTPAuditTenantIsolation(t *testing.T) {
	h := newAPIHarness(t)
	h.seed(
		ports.AuditEvent{TenantID: "tenant-a", Action: "group.create", ResourceType: "group", ResourceID: "g1"},
		ports.AuditEvent{TenantID: "tenant-b", Action: "group.create", ResourceType: "group", ResourceID: "g2"},
	)

	res := h.do(http.MethodGet, "/v1/admin/audit?offset=0", "tenant-a")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	items, _ := res.json(t)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("tenant-a items = %d, want 1", len(items))
	}
	item, _ := items[0].(map[string]any)
	if item["tenant_id"] != "tenant-a" {
		t.Fatalf("leaked tenant %v", item["tenant_id"])
	}

	res = h.do(http.MethodGet, "/v1/admin/audit?tenant_id=tenant-b", "tenant-a")
	if res.status != http.StatusForbidden || res.code(t) != "scope.insufficient" {
		t.Fatalf("cross-tenant query status=%d code=%q", res.status, res.code(t))
	}

	res = h.do(http.MethodGet, "/v1/admin/audit?tenant_id=tenant-b&offset=0", "platform")
	if res.status != http.StatusOK {
		t.Fatalf("platform tenant filter status = %d", res.status)
	}
	if items, _ := res.json(t)["items"].([]any); len(items) != 1 {
		t.Fatalf("platform tenant filter items = %d, want 1", len(items))
	}
}

func TestHTTPAuditCursorPagination(t *testing.T) {
	h := newAPIHarness(t)
	for i := 0; i < 3; i++ {
		h.seed(ports.AuditEvent{TenantID: "tenant-a", Action: "group.create", ResourceType: "group",
			ResourceID: "g" + string(rune('a'+i))})
	}
	res := h.do(http.MethodGet, "/v1/admin/audit?limit=2", "tenant-a")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	body := res.json(t)
	items, _ := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	if _, ok := body["total"]; ok {
		t.Fatalf("cursor mode must not return total: %s", res.body)
	}
	cursor, _ := body["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("cursor mode must return next_cursor: %s", res.body)
	}
	res = h.do(http.MethodGet, "/v1/admin/audit?limit=2&cursor="+cursor, "tenant-a")
	if res.status != http.StatusOK {
		t.Fatalf("second page status = %d body=%s", res.status, res.body)
	}
	second, _ := res.json(t)["items"].([]any)
	if len(second) != 1 {
		t.Fatalf("second page items = %d, want 1", len(second))
	}
}

func TestHTTPAuditExportCSV(t *testing.T) {
	h := newAPIHarness(t)
	h.seed(
		ports.AuditEvent{TenantID: "tenant-a", ActorID: "u1", Action: "group.create", ResourceType: "group",
			ResourceID: "=cmd|' /C calc'!A0", RequestID: "req-1",
			Before: map[string]any{}, After: map[string]any{"name": "=SUM(A1)", "note": "a,b\n c"}},
		ports.AuditEvent{TenantID: "tenant-a", ActorID: "@u2", Action: "group.create", ResourceType: "group",
			ResourceID: "-g2,with\nnewline", RequestID: "req-2"},
	)

	res := h.do(http.MethodGet, "/v1/admin/audit/export", "platform")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	if ct := res.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/csv") {
		t.Fatalf("content-type = %q", ct)
	}
	if cd := res.header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, ".csv") {
		t.Fatalf("content-disposition = %q", cd)
	}

	records, err := csv.NewReader(bytes.NewReader(res.body)).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	wantHeader := []string{"id", "tenant_id", "actor_id", "action", "resource_type", "resource_id", "before", "after", "request_id", "at"}
	if len(records) != 3 {
		t.Fatalf("csv rows = %d, want header plus two data rows", len(records))
	}
	if strings.Join(records[0], "|") != strings.Join(wantHeader, "|") {
		t.Fatalf("header = %v", records[0])
	}
	rowsByRequest := map[string][]string{}
	for _, row := range records[1:] {
		rowsByRequest[row[8]] = row
	}
	row, ok := rowsByRequest["req-1"]
	if !ok {
		t.Fatalf("export lost req-1: %v", records)
	}
	if row[5] != "'=cmd|' /C calc'!A0" {
		t.Fatalf("resource_id cell = %q, formula must be neutralized", row[5])
	}
	if row[2] != "u1" {
		t.Fatalf("actor cell = %q", row[2])
	}
	// JSON summaries start with '{': they are not formulas and keep their
	// exact JSON bytes.
	if row[7] != `{"name": "=SUM(A1)"}` {
		t.Fatalf("after cell = %q", row[7])
	}
	second, ok := rowsByRequest["req-2"]
	if !ok {
		t.Fatalf("export lost req-2: %v", records)
	}
	if second[2] != "'@u2" {
		t.Fatalf("actor cell = %q, '@' formula must be neutralized", second[2])
	}
	if second[5] != "'-g2,with\nnewline" {
		t.Fatalf("resource_id cell = %q, '-' formula must be neutralized and RFC 4180 escaping kept", second[5])
	}

	// The export itself must be audited.
	res = h.do(http.MethodGet, "/v1/admin/audit?action=audit.export&offset=0", "platform")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d", res.status)
	}
	items, _ := res.json(t)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("export audit rows = %d, want 1", len(items))
	}
	after, _ := items[0].(map[string]any)["after"].(map[string]any)
	if after["rows"] != float64(2) {
		t.Fatalf("export audit after = %#v", after)
	}
}

func TestHTTPAuditExportRejectsOversizedExport(t *testing.T) {
	h := newAPIHarness(t, func(d *audit.Deps) { d.ExportMaxRows = 2 })
	for i := 0; i < 3; i++ {
		h.seed(ports.AuditEvent{TenantID: "tenant-a", Action: "group.create", ResourceType: "group",
			ResourceID: "g" + string(rune('a'+i))})
	}
	res := h.do(http.MethodGet, "/v1/admin/audit/export", "tenant-a")
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	if code := res.code(t); code != "limit.export_too_large" {
		t.Fatalf("code = %q, want limit.export_too_large", code)
	}
	envelope, _ := res.json(t)["error"].(map[string]any)
	details, _ := envelope["details"].(map[string]any)
	if _, ok := details["max_rows"]; !ok {
		t.Fatalf("details = %#v, want max_rows", details)
	}

	bytesHarness := newAPIHarness(t, func(d *audit.Deps) { d.ExportMaxBytes = 64 })
	bytesHarness.seed(ports.AuditEvent{TenantID: "tenant-a", Action: "group.create", ResourceType: "group",
		ResourceID: strings.Repeat("x", 200)})
	res = bytesHarness.do(http.MethodGet, "/v1/admin/audit/export", "tenant-a")
	if res.status != http.StatusUnprocessableEntity || res.code(t) != "limit.export_too_large" {
		t.Fatalf("byte cap status=%d code=%q", res.status, res.code(t))
	}
}

// TestHTTPAsyncAuditExportIsMounted flips the M1 expectation: M2 mounts the
// asynchronous export (F-PLT-005), so the route is no longer a 404. An empty
// body is the validation failure that proves the handler was reached; the full
// behaviour is covered by export_async_test.go.
func TestHTTPAsyncAuditExportIsMounted(t *testing.T) {
	h := newAPIHarness(t)
	res := h.do(http.MethodPost, "/v1/admin/audit/exports", "platform")
	if res.status == http.StatusNotFound {
		t.Fatalf("the asynchronous export is not mounted: %d %s", res.status, res.body)
	}
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 for the missing body: %s", res.status, res.body)
	}
}

func TestHTTPAlertListAndAck(t *testing.T) {
	h := newAPIHarness(t)
	ctx := context.Background()
	h.svc.Emit(ctx, ports.AlertEvent{TenantID: "tenant-a", Level: "error", Source: audit.SourceDBWrite, Summary: "db"})
	h.svc.Emit(ctx, ports.AlertEvent{TenantID: "tenant-b", Level: "error", Source: audit.SourceDBWrite, Summary: "db"})
	h.svc.Emit(ctx, ports.AlertEvent{TenantID: "tenant-a", Level: "warning", Source: audit.SourceConfigNotify, Summary: "notify"})
	h.svc.FlushAlerts(ctx)

	res := h.do(http.MethodGet, "/v1/admin/alerts?offset=0", "tenant-a")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	items, _ := res.json(t)["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("tenant-a alerts = %d, want 2", len(items))
	}
	first, _ := items[0].(map[string]any)
	for _, field := range []string{"id", "level", "source", "summary", "count", "acknowledged", "created_at"} {
		if _, ok := first[field]; !ok {
			t.Fatalf("alert is missing %q: %#v", field, first)
		}
	}

	res = h.do(http.MethodGet, "/v1/admin/alerts?level=error&acknowledged=false&offset=0", "tenant-a")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	if items, _ := res.json(t)["items"].([]any); len(items) != 1 {
		t.Fatalf("filtered alerts = %d, want 1", len(items))
	}

	id, _ := first["id"].(string)
	res = h.do(http.MethodPost, "/v1/admin/alerts/"+id+":ack", "tenant-a")
	if res.status != http.StatusNoContent {
		t.Fatalf("ack status = %d body=%s", res.status, res.body)
	}
	res = h.do(http.MethodPost, "/v1/admin/alerts/"+id+":ack", "tenant-a")
	if res.status != http.StatusNoContent {
		t.Fatalf("repeat ack status = %d body=%s", res.status, res.body)
	}
	res = h.do(http.MethodGet, "/v1/admin/alerts?acknowledged=true&offset=0", "tenant-a")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d", res.status)
	}
	if items, _ := res.json(t)["items"].([]any); len(items) != 1 {
		t.Fatalf("acknowledged alerts = %d, want 1", len(items))
	}

	res = h.do(http.MethodPost, "/v1/admin/alerts/"+id+":ack", "tenant-b")
	if res.status != http.StatusNotFound {
		t.Fatalf("cross-tenant ack status = %d", res.status)
	}
	res = h.do(http.MethodGet, "/v1/admin/alerts", "member")
	if res.status != http.StatusForbidden || res.code(t) != "scope.insufficient" {
		t.Fatalf("member alerts status=%d code=%q", res.status, res.code(t))
	}
}

func TestHTTPAuditQueryResistsSQLInjection(t *testing.T) {
	h := newAPIHarness(t)
	h.seed(ports.AuditEvent{TenantID: "tenant-a", Action: "group.create", ResourceType: "group", ResourceID: "g1"})
	res := h.do(http.MethodGet, "/v1/admin/audit?actor_id=%27+OR+1%3D1+--&offset=0", "platform")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	if items, _ := res.json(t)["items"].([]any); len(items) != 0 {
		t.Fatalf("injection attempt returned %d rows", len(items))
	}
}

func TestHTTPAuditDoesNotLeakSecrets(t *testing.T) {
	h := newAPIHarness(t)
	h.seed(ports.AuditEvent{TenantID: "tenant-a", ActorID: "u1", Action: "user.update", ResourceType: "user",
		ResourceID: "u1", RequestID: "req-secret",
		Before: map[string]any{"email": "old@example.test", "password": "hunter2", "access_token": "tok-123"},
		After:  map[string]any{"email": "new@example.test", "password": "hunter3"}})

	res := h.do(http.MethodGet, "/v1/admin/audit?offset=0", "tenant-a")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d", res.status)
	}
	if strings.Contains(string(res.body), "hunter") || strings.Contains(string(res.body), "tok-123") {
		t.Fatalf("audit response leaks secrets: %s", res.body)
	}
	if !strings.Contains(string(res.body), "old@example.test") {
		t.Fatalf("audit response lost the explainable email value: %s", res.body)
	}
	if logs := h.logs.String(); strings.Contains(logs, "hunter") || strings.Contains(logs, "tok-123") {
		t.Fatalf("logs leak audit values: %s", logs)
	}
}

func TestHTTPInternalErrorsAreSanitized(t *testing.T) {
	h := newAPIHarness(t)
	if _, err := h.pool.Exec(context.Background(), "ALTER TABLE audit_logs RENAME TO audit_logs_hidden"); err != nil {
		t.Fatalf("hide audit table: %v", err)
	}
	res := h.do(http.MethodGet, "/v1/admin/audit?offset=0", "platform")
	if res.status != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	if res.code(t) != "internal.error" {
		t.Fatalf("code = %q, want internal.error", res.code(t))
	}
	body := strings.ToLower(string(res.body))
	for _, leak := range []string{"audit_logs", "relation", "sql", "pgx"} {
		if strings.Contains(body, leak) {
			t.Fatalf("error body leaks internals (%q): %s", leak, res.body)
		}
	}
	if logs := strings.ToLower(h.logs.String()); strings.Contains(logs, "hunter") {
		t.Fatalf("logs leak values: %s", h.logs.String())
	}
}

func TestHTTPAuditExportRespectsTenantScope(t *testing.T) {
	h := newAPIHarness(t)
	h.seed(
		ports.AuditEvent{TenantID: "tenant-a", Action: "group.create", ResourceType: "group", ResourceID: "g1"},
		ports.AuditEvent{TenantID: "tenant-b", Action: "group.create", ResourceType: "group", ResourceID: "g2"},
	)
	res := h.do(http.MethodGet, "/v1/admin/audit/export", "tenant-a")
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.status, res.body)
	}
	if strings.Contains(string(res.body), "tenant-b") || strings.Contains(string(res.body), "g2") {
		t.Fatalf("tenant export leaked other tenant rows: %s", res.body)
	}
	if !strings.Contains(string(res.body), "g1") {
		t.Fatalf("tenant export lost its own row: %s", res.body)
	}
}
