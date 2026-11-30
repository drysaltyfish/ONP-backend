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

	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/config"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/server"
)

// Run boots the process, serving even when migrations fail so that
// liveness stays 200 while readiness reports 503.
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

	audit := ports.LogAudit{Log: log}
	alert := ports.LogAlert{Log: log}
	var migrationErr error
	if err := db.Migrate(ctx, pool); err != nil {
		migrationErr = err
		log.ErrorContext(ctx, "migration failed", "error", err)
		alert.Emit(ctx, ports.AlertEvent{Level: "critical", Source: "migration", Summary: err.Error()})
	}
	signer, err := identity.NewSigner(cfg.JWTSecret)
	if err != nil {
		return err
	}
	ident := identity.New(identity.Deps{Pool: pool, Signer: signer, Audit: audit, Log: log})
	bus := events.NewBus(pool, log)
	bus.Subscribe(identity.EventAuthChanged, ident.OnEvent)
	bus.Subscribe(identity.EventAuthzChanged, ident.OnEvent)
	bus.Start(ctx)
	defer bus.Close()

	// Bootstrap is only meaningful once the schema exists; a failed migration
	// already keeps the process alive but not ready.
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
	srv := server.New(server.Deps{
		Config: cfg, Log: log, Pool: pool, Bus: bus, Audit: audit, Alert: alert, Ready: ready,
		Authenticator: ident.Authenticator(), Mount: ident.Mount, PublicPaths: ident.PublicPaths(),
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
