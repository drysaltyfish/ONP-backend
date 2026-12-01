package audit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/config"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/server"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/go-chi/chi/v5"
)

type stackResponse struct {
	status int
	raw    []byte
}

func stackRequest(t *testing.T, ts *httptest.Server, method, path, token string, body any, headers map[string]string) stackResponse {
	t.Helper()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, ts.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("request %s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return stackResponse{status: resp.StatusCode, raw: raw}
}

// TestIdentityWritesLandInAudit proves the 02 call points reach the database
// implementation unchanged: the same ports.AuditSink call now persists a row
// with before/after summaries, actor and request_id inside the business tx.
func TestIdentityWritesLandInAudit(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	clk := &clock.Fixed{T: time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)}
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	auditSvc := audit.New(audit.Deps{Pool: pool, Clock: clk, Log: log})
	t.Cleanup(auditSvc.Close)
	signer, err := identity.NewSigner([]byte(strings.Repeat("k", 40)))
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	ident := identity.New(identity.Deps{
		Pool: pool, Clock: clk, Signer: signer, Hasher: identity.FastPasswordHasher(),
		Audit: auditSvc, Log: log,
	})
	if _, err := ident.Bootstrap(ctx, "root-admin", "root@example.test", "root-secret-123"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	srv := server.New(server.Deps{
		Config:        config.Config{RequestTimeout: 10 * time.Second, MaxBodyBytes: 1 << 20},
		Log:           log,
		Pool:          pool,
		Authenticator: ident.Authenticator(),
		Audit:         auditSvc,
		Alert:         auditSvc,
		PublicPaths:   httpx.Routes(ident.Routes()).PublicPaths(),
		Mount: func(v1 chi.Router) {
			httpx.Mount(v1, ident.Routes())
			httpx.Mount(v1, auditSvc.Routes())
		},
	})
	ts := httptest.NewServer(srv.Handler)
	t.Cleanup(ts.Close)

	login := stackRequest(t, ts, http.MethodPost, "/v1/auth/login", "",
		map[string]any{"username": "root-admin", "password": "root-secret-123"}, nil)
	if login.status != http.StatusOK {
		t.Fatalf("login status = %d body=%s", login.status, login.raw)
	}
	var pair struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(login.raw, &pair); err != nil || pair.AccessToken == "" {
		t.Fatalf("login body = %s", login.raw)
	}
	me := stackRequest(t, ts, http.MethodGet, "/v1/auth/me", pair.AccessToken, nil, nil)
	var profile struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(me.raw, &profile); err != nil || profile.User.ID == "" {
		t.Fatalf("me body = %s", me.raw)
	}

	created := stackRequest(t, ts, http.MethodPost, "/v1/tenants", pair.AccessToken,
		map[string]any{
			"name": "Acme", "admin_username": "acme-admin",
			"admin_email": "acme@example.test", "admin_password": "acme-secret-123",
		}, map[string]string{"X-Request-Id": "req-identity-create"})
	if created.status != http.StatusCreated {
		t.Fatalf("create tenant status = %d body=%s", created.status, created.raw)
	}
	var tenant struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(created.raw, &tenant); err != nil || tenant.ID == "" {
		t.Fatalf("tenant body = %s", created.raw)
	}

	res := stackRequest(t, ts, http.MethodGet, "/v1/admin/audit?action=tenant.create&offset=0", pair.AccessToken, nil, nil)
	if res.status != http.StatusOK {
		t.Fatalf("audit status = %d body=%s", res.status, res.raw)
	}
	var page struct {
		Items []struct {
			ID        string         `json:"id"`
			TenantID  string         `json:"tenant_id"`
			ActorID   string         `json:"actor_id"`
			Action    string         `json:"action"`
			RequestID string         `json:"request_id"`
			After     map[string]any `json:"after"`
			At        time.Time      `json:"at"`
		} `json:"items"`
	}
	if err := json.Unmarshal(res.raw, &page); err != nil {
		t.Fatalf("decode audit page: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("tenant.create audit rows = %d, want 1", len(page.Items))
	}
	entry := page.Items[0]
	if entry.ActorID != profile.User.ID {
		t.Fatalf("actor_id = %q, want %q", entry.ActorID, profile.User.ID)
	}
	if entry.TenantID != tenant.ID {
		t.Fatalf("tenant_id = %q, want %q", entry.TenantID, tenant.ID)
	}
	if entry.RequestID != "req-identity-create" {
		t.Fatalf("request_id = %q, want the caller request id", entry.RequestID)
	}
	if entry.After["name"] != tenant.Name {
		t.Fatalf("after = %#v", entry.After)
	}
	if !entry.At.Equal(clk.Now()) {
		t.Fatalf("at = %v, want %v", entry.At, clk.Now())
	}

	res = stackRequest(t, ts, http.MethodGet, "/v1/admin/audit?action=user.create&offset=0", pair.AccessToken, nil, nil)
	if res.status != http.StatusOK {
		t.Fatalf("audit status = %d body=%s", res.status, res.raw)
	}
	if err := json.Unmarshal(res.raw, &page); err != nil {
		t.Fatalf("decode audit page: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("user.create audit rows = %d, want 1", len(page.Items))
	}
	if page.Items[0].After["username"] != "acme-admin" {
		t.Fatalf("after = %#v", page.Items[0].After)
	}
}
