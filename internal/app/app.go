package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bitnp/onp-backend/internal/audit"
	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/link"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/config"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/server"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/views"
	"github.com/go-chi/chi/v5"
)

type retentionFunc func() int

func (f retentionFunc) AuditRetentionDays() int { return f() }

type usageFunc func(ctx context.Context, tenantID string) (configsvc.Usage, error)

func (f usageFunc) Usage(ctx context.Context, tenantID string) (configsvc.Usage, error) {
	return f(ctx, tenantID)
}

type limitsAdapter struct{ svc *configsvc.Service }

func (a limitsAdapter) SetTenantLimits(ctx context.Context, actor identity.Actor, tenantID string, limits map[string]int) error {
	_, err := a.svc.SetTenantLimits(ctx, configsvc.Actor{
		UserID: actor.UserID, TenantID: actor.TenantID, Scopes: actor.Scopes,
	}, tenantID, limits)
	return err
}

// Run boots the process, serving even when migrations fail so that liveness
// stays 200 while readiness reports 503.
func Run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	level, ok := config.ParseLogLevel(cfg.LogLevel)
	if !ok {
		return errors.New("invalid LOG_LEVEL")
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.Level(level)}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	clk := clock.System{}
	ids := idgen.NewULID()

	var migrationErr error
	if err := db.Migrate(ctx, pool); err != nil {
		migrationErr = err
		log.ErrorContext(ctx, "migration failed", "error", err)
	}

	// Audit retention and config reference each other: the audit service needs
	// the effective retention value, the config service needs the audit sink.
	// A lazy provider breaks the construction cycle without a second config
	// store.
	var cfgSvc *configsvc.Service
	var dataSvc *data.Service
	auditSvc := audit.New(audit.Deps{
		Pool:  pool,
		Log:   log,
		Clock: clk,
		IDs:   ids,
		Retention: retentionFunc(func() int {
			if cfgSvc == nil {
				return 180
			}
			return int(cfgSvc.Limits().Limit("", configsvc.KeyAuditRetentionDays))
		}),
	})
	cfgSvc = configsvc.New(configsvc.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk,
		Usage: usageFunc(func(ctx context.Context, tenantID string) (configsvc.Usage, error) {
			if dataSvc == nil {
				return configsvc.Usage{}, nil
			}
			return dataSvc.Usage(ctx, tenantID)
		}),
	})
	signer, err := identity.NewSigner(cfg.JWTSecret)
	if err != nil {
		return err
	}
	checkers := data.NewCheckers(pool)
	policySvc := policy.New(policy.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk, IDs: ids, CacheTTL: 5 * time.Second,
		Fields: checkers, Resources: checkers,
	})
	// The link field type is registered through the public field type seam
	// before the services that default to the process registry are built, so
	// property validation, value normalization and the index strategy all see it.
	if err := link.Install(); err != nil {
		return err
	}
	dataSvc = data.New(data.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk, IDs: ids,
		Policy: policySvc, Config: cfgSvc,
	})
	recordsSvc := records.New(records.Deps{
		Pool: pool, Audit: auditSvc, Alert: auditSvc, Log: log, Clock: clk, IDs: ids,
		Policy: policySvc, Config: cfgSvc, Tables: dataSvc,
	})
	// Link targets are validated against the database inside the write
	// transaction (existence, deletion, tenant/application and row scope).
	linkValidator := link.NewFieldValidator()
	recordsSvc.SetFieldValidator(link.NewValueValidator(link.Deps{
		Registry: fieldtype.Default(), Targets: recordsSvc,
	}))
	querySvc, err := query.New(query.Deps{
		Pool: pool, Log: log, Config: cfgSvc.Limits(), Records: recordsSvc, CursorSecret: cfg.CursorSecret,
		// Link cells are returned as {id,label,dangling} on every read path.
		Decorator: link.NewDecorator(link.Deps{
			Registry: fieldtype.Default(), Targets: recordsSvc, Querier: pool,
		}),
	})
	if err != nil {
		return err
	}
	viewsSvc := views.New(views.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk, IDs: ids,
		Policy: policySvc, Config: cfgSvc, Records: querySvc,
	})
	// The data-model hooks are a struct of function fields: every slice fills its
	// own member, so the view hooks and the link field validator coexist.
	hooks := viewsSvc.Hooks()
	hooks.ValidateField = linkValidator.ValidateField
	dataSvc.SetHooks(hooks)
	ident := identity.New(identity.Deps{
		Pool: pool, Audit: auditSvc, Log: log, Clock: clk, IDs: ids, Signer: signer, Apps: dataSvc,
		Limits: limitsAdapter{svc: cfgSvc},
		GroupGuard: func(ctx context.Context, tenantID, groupID string) error {
			bound, err := policySvc.GroupBound(ctx, tenantID, groupID)
			if err != nil {
				return err
			}
			if bound {
				return policy.GroupBoundError()
			}
			return nil
		},
	})

	bus := events.NewBus(pool, log)
	bus.Subscribe(identity.EventAuthChanged, ident.OnEvent)
	bus.Subscribe(identity.EventAuthzChanged, ident.OnEvent)
	bus.Subscribe(policy.EventAuthChanged, policySvc.OnEvent)
	bus.Subscribe(policy.EventAuthzChanged, policySvc.OnEvent)
	bus.Subscribe(configsvc.EventConfigChanged, cfgSvc.OnEvent)
	bus.Start(ctx)
	defer bus.Close()
	auditSvc.Start(ctx)
	defer auditSvc.Close()
	cfgSvc.Start(ctx)
	defer cfgSvc.Close()
	go func() {
		// Retention cleanup for soft-deleted applications/tables/fields.
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			if _, err := dataSvc.PurgeExpired(ctx); err != nil && ctx.Err() == nil {
				log.WarnContext(ctx, "data retention purge failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	if migrationErr == nil {
		if _, berr := ident.Bootstrap(ctx, cfg.BootstrapUsername, cfg.BootstrapEmail, cfg.BootstrapPassword); berr != nil {
			return berr
		}
	}

	ready := func(ctx context.Context) error {
		if migrationErr != nil {
			return migrationErr
		}
		return db.Ready(ctx, pool)
	}
	mount := func(v1 chi.Router) {
		ident.Mount(v1)
		policySvc.Mount(v1)
		dataSvc.Mount(v1)
		recordsSvc.Mount(v1)
		querySvc.Mount(v1)
		viewsSvc.Mount(v1)
		cfgSvc.Mount(v1)
		auditSvc.Mount(v1)
	}
	srv := server.New(server.Deps{
		Config: cfg, Log: log, Pool: pool, Bus: bus, Audit: auditSvc, Alert: auditSvc, Ready: ready,
		Authenticator: ident.Authenticator(), PublicPaths: ident.PublicPaths(), Mount: mount,
		ExtraMiddleware: []func(http.Handler) http.Handler{cfgSvc.RateLimit()},
	})
	errCh := make(chan error, 1)
	go func() {
		log.InfoContext(ctx, "server starting", "addr", cfg.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	select {
	case <-ctx.Done():
	case err := <-errCh:
		return err
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
