package server

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/config"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Principal is the authenticated caller.
type Principal struct {
	UserID    string
	TenantID  string
	Scopes    []string
	AuthEpoch int64
}

// Authenticator validates a bearer token and returns the caller.
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (Principal, error)
}

// Deps is the server composition input.
type Deps struct {
	Config        config.Config
	Log           *slog.Logger
	Pool          *pgxpool.Pool
	Bus           *events.Bus
	Authenticator Authenticator
	Audit         ports.AuditSink
	Alert         ports.AlertSink
	Ready         func(context.Context) error
	Mount         func(chi.Router)
	// ExtraMiddleware is applied after authentication and before mount, e.g.
	// tenant/user rate limiting.
	ExtraMiddleware []func(http.Handler) http.Handler
	// PublicPaths reports requests that must skip bearer authentication
	// (login and refresh authenticate by credential instead).
	PublicPaths func(*http.Request) bool
}

// New builds the HTTP server with the canonical middleware order.
func New(d Deps) *http.Server {
	r := chi.NewRouter()
	r.NotFound(httpx.NotFound)
	r.MethodNotAllowed(httpx.MethodNotAllowed)
	alert := func(ctx context.Context, source, summary string) {
		if d.Alert != nil {
			d.Alert.Emit(ctx, ports.AlertEvent{Level: "error", Source: source, Summary: summary})
		}
	}
	httpx.SetLogger(d.Log)
	httpx.SetAlert(alert)
	r.Use(httpx.RequestID)
	r.Use(httpx.Recover(d.Log, alert))
	r.Use(httpx.AccessLog(d.Log))
	r.Use(httpx.Timeout(d.Config.RequestTimeout))

	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})
	r.Get("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if d.Ready == nil {
			_, _ = w.Write([]byte("ok"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := d.Ready(ctx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready"))
			return
		}
		_, _ = w.Write([]byte("ok"))
	})

	var store *idempotency.Store
	if d.Pool != nil {
		store = idempotency.NewStore(d.Pool)
	}

	// The request-body policy is a property of each route (httpx.Route.Body and
	// MaxBody) and Mount installs it, so a multipart upload or a streaming
	// download is not forced through the JSON gate. The server only publishes
	// the composition default the JSON routes inherit, and it publishes it on
	// the request (not as process-wide state) so a middleware outside the route
	// chain — the idempotency layer — reads the same value through
	// httpx.PolicyFor before it touches a body.
	r.Route("/v1", func(v1 chi.Router) {
		v1.Use(httpx.BodyDefault(d.Config.MaxBodyBytes))
		if d.Authenticator != nil {
			v1.Use(authMiddleware(d.Authenticator, d.PublicPaths))
		}
		for _, mw := range d.ExtraMiddleware {
			v1.Use(mw)
		}
		if store != nil {
			v1.Use(idempotency.Middleware(store))
		}
		if d.Mount != nil {
			d.Mount(v1)
		}
	})

	return &http.Server{
		Addr:              d.Config.Addr,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

func authMiddleware(a Authenticator, public func(*http.Request) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if public != nil && public(r) {
				next.ServeHTTP(w, r)
				return
			}
			header := r.Header.Get("Authorization")
			token := ""
			if strings.HasPrefix(header, "Bearer ") {
				token = strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
			}
			if token == "" {
				// Browsers cannot set Authorization on a WebSocket handshake;
				// the collaboration endpoint accepts the same access token in
				// the query string (the access log never records the query).
				if r.URL.Path == "/v1/collab" {
					token = strings.TrimSpace(r.URL.Query().Get("access_token"))
				}
				if token == "" {
					w.Header().Set("WWW-Authenticate", "Bearer")
					errs.Write(w, r, errs.Unauthorized("auth.token_missing", "missing bearer token"))
					return
				}
			}
			p, err := a.Authenticate(r.Context(), token)
			if err != nil {
				if e, ok := errs.As(err); ok {
					errs.Write(w, r, e)
				} else {
					errs.Write(w, r, errs.Unauthorized("auth.token_invalid", "invalid token"))
				}
				return
			}
			ctx := reqctx.WithUserID(r.Context(), p.UserID)
			ctx = reqctx.WithTenantID(ctx, p.TenantID)
			ctx = reqctx.WithScopes(ctx, p.Scopes)
			ctx = reqctx.WithAuthEpoch(ctx, p.AuthEpoch)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
