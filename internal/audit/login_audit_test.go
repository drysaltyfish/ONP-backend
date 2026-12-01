package audit_test

import (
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
	"github.com/jackc/pgx/v5/pgxpool"
)

type loginAuditRow struct {
	TenantID   *string
	ActorID    *string
	Action     string
	ResourceID string
	RequestID  string
	Before     []byte
	After      []byte
}

// TestLoginAttemptsAreAudited proves the login path persists auth.login and
// auth.login_failed through the AuditSink in the same transaction that records
// the attempt, and that neither summary carries the password.
func TestLoginAttemptsAreAudited(t *testing.T) {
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
		},
	})
	ts := httptest.NewServer(srv.Handler)
	t.Cleanup(ts.Close)

	ok := stackRequest(t, ts, http.MethodPost, "/v1/auth/login", "",
		map[string]any{"username": "root-admin", "password": "root-secret-123"},
		map[string]string{"X-Request-Id": "req-login-ok"})
	if ok.status != http.StatusOK {
		t.Fatalf("login status = %d body=%s", ok.status, ok.raw)
	}
	bad := stackRequest(t, ts, http.MethodPost, "/v1/auth/login", "",
		map[string]any{"username": "root-admin", "password": "wrong-secret-123"},
		map[string]string{"X-Request-Id": "req-login-bad"})
	if bad.status != http.StatusUnauthorized {
		t.Fatalf("failed login status = %d body=%s", bad.status, bad.raw)
	}

	var rootID string
	if err := pool.QueryRow(ctx, "SELECT id FROM users WHERE username=$1", "root-admin").Scan(&rootID); err != nil {
		t.Fatalf("root user: %v", err)
	}
	rows := loginAuditRows(t, pool)
	if len(rows) != 2 {
		t.Fatalf("audit rows = %d, want 2: %+v", len(rows), rows)
	}

	success := rows["auth.login"]
	if success == nil {
		t.Fatalf("auth.login row missing: %+v", rows)
	}
	if success.ActorID == nil || *success.ActorID != rootID || success.ResourceID != rootID {
		t.Fatalf("auth.login actor/resource = %v/%q, want %q", success.ActorID, success.ResourceID, rootID)
	}
	if success.TenantID != nil {
		t.Fatalf("platform administrator login tenant = %v, want NULL", *success.TenantID)
	}
	if success.RequestID != "req-login-ok" {
		t.Fatalf("auth.login request_id = %q", success.RequestID)
	}
	if success.Before != nil {
		t.Fatalf("auth.login before = %s, want NULL", success.Before)
	}
	if after := decodeSummary(t, success.After); after["username"] != "root-admin" || after["outcome"] != "success" {
		t.Fatalf("auth.login after = %v", after)
	}

	failed := rows["auth.login_failed"]
	if failed == nil {
		t.Fatalf("auth.login_failed row missing: %+v", rows)
	}
	if failed.RequestID != "req-login-bad" {
		t.Fatalf("auth.login_failed request_id = %q", failed.RequestID)
	}
	if after := decodeSummary(t, failed.After); after["username"] != "root-admin" || after["reason"] != "invalid_credentials" {
		t.Fatalf("auth.login_failed after = %v", after)
	}

	for _, row := range []*loginAuditRow{success, failed} {
		for _, secret := range []string{"root-secret-123", "wrong-secret-123", "password"} {
			if strings.Contains(string(row.After), secret) {
				t.Fatalf("%s summary leaks %q: %s", row.Action, secret, row.After)
			}
		}
	}

	var attempts int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM login_attempts WHERE username=$1", "root-admin").Scan(&attempts); err != nil {
		t.Fatalf("count attempts: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("login_attempts rows = %d, want 2 (one per login, committed with its audit)", attempts)
	}
}

// loginAuditRows indexes the login audit rows by action.
func loginAuditRows(t *testing.T, pool *pgxpool.Pool) map[string]*loginAuditRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT tenant_id, actor_id, action, resource_id, request_id,
		before_summary, after_summary FROM audit_logs WHERE action IN ('auth.login', 'auth.login_failed')`,
	)
	if err != nil {
		t.Fatalf("query audit rows: %v", err)
	}
	defer rows.Close()
	out := map[string]*loginAuditRow{}
	for rows.Next() {
		row := &loginAuditRow{}
		if err := rows.Scan(&row.TenantID, &row.ActorID, &row.Action, &row.ResourceID, &row.RequestID,
			&row.Before, &row.After); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		out[row.Action] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate audit rows: %v", err)
	}
	return out
}

func decodeSummary(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	if raw == nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode summary: %v", err)
	}
	return out
}
