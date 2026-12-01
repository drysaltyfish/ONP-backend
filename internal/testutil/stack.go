// Package testutil assembles the test application: one embedded PostgreSQL
// database per test, the production service graph from app.Build, an httptest
// server with the production middleware chain, and the seed builder that
// writes fixtures through the production write paths.
package testutil

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/app"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/config"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	platformserver "github.com/bitnp/onp-backend/internal/platform/server"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The test credential headers. X-Test-Tenant carries the tenant id (or
// "tenant:user"); X-Test-User, X-Test-Scopes and X-Test-Request refine it.
// They are read by the stack's authentication bridge, never by the services.
const (
	HeaderTenant  = "X-Test-Tenant"
	HeaderUser    = "X-Test-User"
	HeaderScopes  = "X-Test-Scopes"
	HeaderRequest = "X-Test-Request"
)

// testTokenPrefix marks the synthetic bearer token the bridge derives from the
// X-Test-* headers. A real session token never carries it.
const testTokenPrefix = "xtest:"

// testSecret keys the session tokens and the query cursors of a stack. Both
// signers require at least 32 bytes.
const testSecret = "onp-test-stack-secret-0123456789abcdef"

// DefaultPassword is the password of every seeded user and the password
// LoginAs installs before it logs in.
const DefaultPassword = "onp-test-password-123"

// Stack is the assembled application of one test: a migrated database, the
// service graph built by app.Build and an httptest server whose middleware
// chain is the production one. Everything it creates is released by
// t.Cleanup.
type Stack struct {
	Pool    *pgxpool.Pool
	Runtime *app.Runtime
	Server  *httptest.Server

	t      testing.TB
	client *http.Client
	next   atomic.Uint32
}

// StackOptions carries the assembly seams a package needs from the application
// graph. A zero option keeps the NewStack defaults. The seams exist because
// they are construction-time inputs of app.Build, not runtime knobs: a test
// that asserts exact timestamps needs the clock every service receives, and a
// test that captures log lines needs the logger the services were built with.
// Neither can be replaced after Build.
type StackOptions struct {
	// Clock pins the clock every service uses; nil keeps the system clock.
	Clock clock.Clock
	// Log receives the application logs; nil keeps a discard logger at error level.
	Log *slog.Logger
	// KeepAuditIdle leaves the alert consumer and the retention loop stopped so
	// a test owns the alert queue and drives it with FlushAlerts. The audit
	// service itself is the same one app.Build assembles; only the background
	// consumer is paused.
	KeepAuditIdle bool
}

// NewStack assembles the full application and serves it from an httptest
// server. The pool (and the database behind it) is dropped when the test
// finishes. The constructor cannot be named Stack: a package cannot declare a
// type and a function with the same name.
func NewStack(t *testing.T) *Stack {
	t.Helper()
	return newStack(t, StackOptions{})
}

// NewStackWith assembles the same application as NewStack with the supplied
// assembly seams. It accepts testing.TB so benchmarks can use the assembled
// graph as well; NewStack stays the plain testing.T entry point.
func NewStackWith(tb testing.TB, opts StackOptions) *Stack {
	tb.Helper()
	return newStack(tb, opts)
}

// newStack is the single assembly of a test application: one migrated
// database, app.Build with the requested seams, and an httptest server whose
// middleware chain is the production one. NewStack and NewStackWith are thin
// entry points over it.
func newStack(tb testing.TB, opts StackOptions) *Stack {
	tb.Helper()
	log := opts.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	}
	pool := Pool(tb)
	runtime, err := app.Build(context.Background(), app.Deps{
		Pool: pool, Log: log, Clock: opts.Clock, IDs: idgen.Or(nil),
		CursorSecret: []byte(testSecret), JWTSecret: testSecret,
	})
	if err != nil {
		tb.Fatalf("build application: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	// The production composition root starts the same loops; tests must not
	// observe a half-running graph.
	runtime.Bus.Start(ctx)
	if !opts.KeepAuditIdle {
		runtime.Audit.Start(ctx)
	}
	runtime.Config.Start(ctx)

	auth := testAuthenticator{real: runtime.Authenticator}
	srv := platformserver.New(platformserver.Deps{
		Config: config.Config{RequestTimeout: 30 * time.Second, MaxBodyBytes: 1 << 20},
		Log:    log, Pool: pool, Bus: runtime.Bus, Audit: runtime.Audit, Alert: runtime.Audit,
		Authenticator: auth, PublicPaths: runtime.PublicPaths(), Mount: runtime.Mount,
		ExtraMiddleware: []func(http.Handler) http.Handler{runtime.Config.RateLimit()},
	})
	srv.Handler = withTestAuth(srv.Handler)
	stack := &Stack{
		Pool: pool, Runtime: runtime, Server: httptest.NewServer(srv.Handler),
		t:      tb,
		client: &http.Client{Timeout: 60 * time.Second},
	}
	tb.Cleanup(func() {
		stack.Server.Close()
		runtime.Audit.Close()
		runtime.Close()
		cancel()
	})
	return stack
}

// Client returns the HTTP client of the stack. Requests authenticate through
// the X-Test-* headers; LoginAs returns a client that carries a real session
// token instead.
func (s *Stack) Client() *http.Client {
	client := *s.client
	return &client
}

// withTestAuth turns the X-Test-* headers into the synthetic bearer token the
// testing authenticator accepts, so the production authentication middleware
// still runs and still answers 401 for a request without credentials.
func withTestAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			next.ServeHTTP(w, r)
			return
		}
		tenant := strings.TrimSpace(r.Header.Get(HeaderTenant))
		user := strings.TrimSpace(r.Header.Get(HeaderUser))
		if tenant == "" {
			next.ServeHTTP(w, r)
			return
		}
		if split, rest, ok := strings.Cut(tenant, ":"); ok {
			tenant = strings.TrimSpace(split)
			if user == "" {
				user = strings.TrimSpace(rest)
			}
		}
		req := r.Clone(r.Context())
		req.Header = r.Header.Clone()
		req.Header.Set("Authorization", "Bearer "+testToken(tenant, user, strings.TrimSpace(r.Header.Get(HeaderScopes))))
		if id := strings.TrimSpace(r.Header.Get(HeaderRequest)); id != "" && r.Header.Get("X-Request-Id") == "" {
			req.Header.Set("X-Request-Id", id)
		}
		next.ServeHTTP(w, req)
	})
}

type testCredential struct {
	Tenant string `json:"tenant"`
	User   string `json:"user,omitempty"`
	Scopes string `json:"scopes,omitempty"`
}

func testToken(tenant, user, scopes string) string {
	raw, err := json.Marshal(testCredential{Tenant: tenant, User: user, Scopes: scopes})
	if err != nil {
		return testTokenPrefix
	}
	return testTokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

// testAuthenticator resolves the synthetic test token and delegates every
// other token to the identity authenticator, so a real session created by
// LoginAs works against the same server.
type testAuthenticator struct {
	real platformserver.Authenticator
}

func (a testAuthenticator) Authenticate(ctx context.Context, token string) (platformserver.Principal, error) {
	if !strings.HasPrefix(token, testTokenPrefix) {
		if a.real == nil {
			return platformserver.Principal{}, errs.Unauthorized("auth.token_invalid", "invalid token")
		}
		return a.real.Authenticate(ctx, token)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, testTokenPrefix))
	if err != nil {
		return platformserver.Principal{}, errs.Unauthorized("auth.token_invalid", "invalid test token")
	}
	var credential testCredential
	if err := json.Unmarshal(raw, &credential); err != nil || credential.Tenant == "" {
		return platformserver.Principal{}, errs.Unauthorized("auth.token_invalid", "invalid test token")
	}
	return platformserver.Principal{
		TenantID: credential.Tenant,
		UserID:   credential.User,
		Scopes:   splitScopes(credential.Scopes),
	}, nil
}

func splitScopes(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// LoginAs returns a client whose requests carry a real access token for
// userID. The session is created by POST /v1/auth/login, the production
// credential path; a tenant user whose password the test did not choose is
// reset to DefaultPassword first. A user without a tenant (a platform
// administrator) is logged in with DefaultPassword directly, so bootstrap it
// with that password.
func (s *Stack) LoginAs(userID string) *http.Client {
	s.t.Helper()
	ctx := context.Background()
	tenantID, username, err := s.userIdentity(ctx, userID)
	if err != nil {
		s.t.Fatalf("login as %s: %v", userID, err)
	}
	pair, status, body, err := s.login(username, DefaultPassword)
	if err != nil {
		s.t.Fatalf("login as %s: %v", userID, err)
	}
	if pair.AccessToken == "" && tenantID != "" {
		// The account has another password: install the test one and retry.
		actor := identity.Actor{UserID: userID, TenantID: tenantID, Scopes: []string{identity.ScopeTenantAdmin}}
		if err := s.Runtime.Identity.ResetPassword(ctx, actor, userID, DefaultPassword); err != nil {
			s.t.Fatalf("login as %s: reset password: %v", userID, err)
		}
		pair, status, body, err = s.login(username, DefaultPassword)
		if err != nil {
			s.t.Fatalf("login as %s: %v", userID, err)
		}
	}
	if pair.AccessToken == "" {
		s.t.Fatalf("login as %s: %d %s", userID, status, body)
	}
	return &http.Client{
		Timeout:   60 * time.Second,
		Transport: bearerTransport{base: s.transport(), token: pair.AccessToken},
	}
}

type tokenPair struct {
	AccessToken string `json:"access_token"`
}

func (s *Stack) login(username, password string) (tokenPair, int, string, error) {
	payload, err := json.Marshal(map[string]string{"username": username, "password": password})
	if err != nil {
		return tokenPair{}, 0, "", err
	}
	res, err := s.Client().Post(s.Server.URL+"/v1/auth/login", "application/json", bytes.NewReader(payload))
	if err != nil {
		return tokenPair{}, 0, "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return tokenPair{}, res.StatusCode, "", err
	}
	var pair tokenPair
	if res.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, &pair); err != nil {
			return tokenPair{}, res.StatusCode, string(body), err
		}
	}
	return pair, res.StatusCode, string(body), nil
}

// userIdentity resolves the tenant and login name of one user id.
func (s *Stack) userIdentity(ctx context.Context, userID string) (string, string, error) {
	var tenantID *string
	var username string
	if err := s.Pool.QueryRow(ctx, "SELECT tenant_id, username FROM users WHERE id = $1", userID).Scan(&tenantID, &username); err != nil {
		return "", "", fmt.Errorf("load user: %w", err)
	}
	if tenantID == nil {
		return "", username, nil
	}
	return *tenantID, username, nil
}

func (s *Stack) transport() http.RoundTripper {
	if tr := s.Server.Client().Transport; tr != nil {
		return tr
	}
	return http.DefaultTransport
}

// bearerTransport authenticates every request with one access token.
type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(clone)
}
