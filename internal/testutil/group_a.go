// Package-level bridge used by the packages migrated in refactor-03 group A
// (audit, configsvc, data, records, query).
//
// testutil.NewStack fixes the service clock to the system clock and the logger
// to a discard logger. Those packages assert exact timestamps (audit windows,
// ack times, retention windows, record versions after a simulated month) and
// capture log lines (audit sanitization, unindexed-sort degradation), so they
// need those two seams at assembly time. app.Deps already carries Clock and
// Log; NewStack simply does not expose them. This constructor is the same
// assembly as NewStack (stack.go) with the two seams passed through, and it
// must be folded into NewStack once the shared API accepts them.
package testutil

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/app"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/config"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	platformserver "github.com/bitnp/onp-backend/internal/platform/server"
)

// StackOptions carries the assembly seams a group-A package needs from the
// application graph. A zero option keeps the NewStack defaults.
type StackOptions struct {
	// Clock pins the clock every service uses; nil keeps the system clock.
	Clock clock.Clock
	// Log receives the application logs; nil keeps a discard logger at error level.
	Log *slog.Logger
	// KeepAuditIdle leaves the alert consumer and the retention loop stopped so
	// a test owns the alert queue and drives it with FlushAlerts. The audit
	// service itself is the same one app.Build assembles; only the background
	// consumer is paused, exactly like the per-package harnesses it replaces.
	KeepAuditIdle bool
}

// WithTestAuth exposes the header-to-synthetic-token bridge for a variant
// server that has to assemble its own middleware chain (a package whose service
// needs construction-time seams app.Build does not expose). It is the same
// bridge NewStack installs; no header parsing is copied.
func WithTestAuth(next http.Handler) http.Handler { return withTestAuth(next) }

// TestAuthenticator returns the authenticator of a stack: it accepts the
// synthetic X-Test credential and delegates every other token to the real
// identity authenticator. A variant server pairs it with WithTestAuth to keep
// the production authentication middleware.
func (s *Stack) TestAuthenticator() platformserver.Authenticator {
	return testAuthenticator{real: s.Runtime.Authenticator}
}

// NewStackWith assembles the same application as NewStack with the supplied
// clock and logger. It accepts testing.TB so benchmarks can use the assembled
// graph as well; NewStack is kept as the plain testing.T entry point.
func NewStackWith(tb testing.TB, opts StackOptions) *Stack {
	tb.Helper()
	log := opts.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	}
	pool := Pool(tb)
	runtime, err := app.Build(context.Background(), app.Deps{
		Pool: pool, Log: log, Clock: opts.Clock, IDs: idgen.NewULID(),
		CursorSecret: []byte(testSecret), JWTSecret: testSecret,
	})
	if err != nil {
		tb.Fatalf("build application: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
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
