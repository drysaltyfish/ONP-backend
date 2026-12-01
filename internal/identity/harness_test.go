package identity_test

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

	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/config"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/server"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

const (
	platformPassword = "platform-secret-123"
	tenantPassword   = "tenant-secret-123"
	userPassword     = "member-secret-123"
)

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

// logBuffer collects the log lines one harness emits so a test can assert that
// an outage was reported instead of being swallowed.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type harness struct {
	t     *testing.T
	pool  *pgxpool.Pool
	clock *clock.Fixed
	svc   *identity.Service
	ts    *httptest.Server
	audit *auditRecorder
	logs  *logBuffer
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	rec := &auditRecorder{}
	h := buildHarness(t, testutil.Pool(t), &clock.Fixed{T: time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)}, rec)
	h.audit = rec
	return h
}

// withSink rebuilds the HTTP surface over the same database and clock but with
// a different audit sink. A test seeds its fixtures through a healthy sink and
// then exercises one write while the sink is failing, so the fixtures do not
// have to survive the outage themselves.
func (h *harness) withSink(sink ports.AuditSink) *harness {
	h.t.Helper()
	return buildHarness(h.t, h.pool, h.clock, sink)
}

func buildHarness(t *testing.T, pool *pgxpool.Pool, clk *clock.Fixed, sink ports.AuditSink) *harness {
	t.Helper()
	logs := &logBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelError}))
	signer, err := identity.NewSigner([]byte(strings.Repeat("k", 40)))
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	// seam: identity 豁免：需要固定时钟、FastPasswordHasher 与可失败审计 sink
	svc := identity.New(identity.Deps{
		Pool: pool, Clock: clk, Signer: signer,
		Hasher: identity.FastPasswordHasher(), Audit: sink, Log: log,
	})
	routes := httpx.Routes(svc.Routes())
	srv := server.New(server.Deps{
		Config:        config.Config{RequestTimeout: 10 * time.Second, MaxBodyBytes: 1 << 20},
		Log:           log,
		Pool:          pool,
		Authenticator: svc.Authenticator(),
		Audit:         sink,
		Mount:         routes.Mount,
		PublicPaths:   routes.PublicPaths(),
	})
	h := &harness{t: t, pool: pool, clock: clk, svc: svc, logs: logs, ts: httptest.NewServer(srv.Handler)}
	t.Cleanup(h.ts.Close)
	return h
}

// logged reports whether the harness logged a line containing fragment.
func (h *harness) logged(fragment string) bool {
	return strings.Contains(h.logs.String(), fragment)
}

type apiResponse struct {
	status int
	header http.Header
	body   map[string]any
	raw    map[string]json.RawMessage
}

func (r apiResponse) code() string {
	if r.body == nil {
		return ""
	}
	envelope, _ := r.body["error"].(map[string]any)
	code, _ := envelope["code"].(string)
	return code
}

func (r apiResponse) message() string {
	if r.body == nil {
		return ""
	}
	envelope, _ := r.body["error"].(map[string]any)
	message, _ := envelope["message"].(string)
	return message
}

func (r apiResponse) str(key string) string {
	v, _ := r.body[key].(string)
	return v
}

func (r apiResponse) number(key string) float64 {
	v, _ := r.body[key].(float64)
	return v
}

func (h *harness) do(method, path string, body any, token string, headers map[string]string) apiResponse {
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
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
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

func (h *harness) get(path, token string) apiResponse {
	return h.do(http.MethodGet, path, nil, token, nil)
}

func (h *harness) post(path string, body any, token string) apiResponse {
	return h.do(http.MethodPost, path, body, token, nil)
}

func (h *harness) postWithHeaders(path string, body any, token string, headers map[string]string) apiResponse {
	return h.do(http.MethodPost, path, body, token, headers)
}

func (h *harness) patch(path string, body any, token string) apiResponse {
	return h.do(http.MethodPatch, path, body, token, nil)
}

func (h *harness) delete(path string, body any, token string) apiResponse {
	return h.do(http.MethodDelete, path, body, token, nil)
}

// --- fixture helpers ---

func (h *harness) bootstrapPlatformAdmin() string {
	h.t.Helper()
	result, err := h.svc.Bootstrap(context.Background(), "root", "root@example.com", platformPassword)
	if err != nil {
		h.t.Fatalf("bootstrap: %v", err)
	}
	if !result.Created {
		h.t.Fatalf("bootstrap did not create the platform administrator")
	}
	return h.login("root", platformPassword)
}

func (h *harness) login(username, password string) string {
	h.t.Helper()
	res := h.post("/v1/auth/login", map[string]any{"username": username, "password": password}, "")
	if res.status != http.StatusOK {
		h.t.Fatalf("login %s: status=%d code=%s body=%v", username, res.status, res.code(), res.body)
	}
	return res.str("access_token")
}

func (h *harness) refreshTokens(username, password string) (string, string) {
	h.t.Helper()
	res := h.post("/v1/auth/login", map[string]any{"username": username, "password": password}, "")
	if res.status != http.StatusOK {
		h.t.Fatalf("login %s: status=%d code=%s", username, res.status, res.code())
	}
	return res.str("access_token"), res.str("refresh_token")
}

func (h *harness) createTenant(platformToken, name, adminUsername, adminEmail, adminPassword string) string {
	h.t.Helper()
	res := h.post("/v1/tenants", map[string]any{
		"name": name, "admin_username": adminUsername,
		"admin_email": adminEmail, "admin_password": adminPassword,
	}, platformToken)
	if res.status != http.StatusCreated {
		h.t.Fatalf("create tenant %s: status=%d code=%s body=%v", name, res.status, res.code(), res.body)
	}
	return res.str("id")
}

func (h *harness) createUser(tenantAdminToken, username, email, password string, groupIDs []string) apiResponse {
	h.t.Helper()
	return h.post("/v1/users", map[string]any{
		"username": username, "email": email, "password": password, "group_ids": groupIDs,
	}, tenantAdminToken)
}

func (h *harness) createGroup(tenantAdminToken, name string) string {
	h.t.Helper()
	res := h.post("/v1/groups", map[string]any{"name": name}, tenantAdminToken)
	if res.status != http.StatusCreated {
		h.t.Fatalf("create group %s: status=%d code=%s", name, res.status, res.code())
	}
	return res.str("id")
}

// tenantFixture creates a tenant with its administrator and returns the tenant
// id plus the administrator access token.
func (h *harness) tenantFixture(platformToken, name string) (string, string) {
	h.t.Helper()
	admin := name + "-admin"
	tentantID := h.createTenant(platformToken, name, admin, admin+"@example.com", tenantPassword)
	return tentantID, h.login(admin, tenantPassword)
}

func (h *harness) tenantIDOf(name string) string {
	h.t.Helper()
	var id string
	err := h.pool.QueryRow(context.Background(), "SELECT id FROM tenants WHERE name=$1", name).Scan(&id)
	if err != nil {
		h.t.Fatalf("tenant %s: %v", name, err)
	}
	return id
}

func (h *harness) userIDOf(username string) string {
	h.t.Helper()
	var id string
	if err := h.pool.QueryRow(context.Background(), "SELECT id FROM users WHERE username=$1", username).Scan(&id); err != nil {
		h.t.Fatalf("user %s: %v", username, err)
	}
	return id
}

func (h *harness) countRows(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		h.t.Fatalf("count: %v", err)
	}
	return n
}

func (h *harness) advance(d time.Duration) { h.clock.Set(h.clock.Now().Add(d)) }
