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

	"github.com/bitnp/onp-backend/internal/platform/config"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/server"
)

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

	var migrationErr error
	if err := db.Migrate(ctx, pool); err != nil {
		migrationErr = err
		log.ErrorContext(ctx, "migration failed", "error", err)
	}

	rt, err := Build(ctx, Deps{
		Pool: pool, Log: log,
		CursorSecret: cfg.CursorSecret, JWTSecret: string(cfg.JWTSecret),
		ArtifactDir: cfg.ArtifactDir,
	})
	if err != nil {
		return err
	}
	defer rt.Close()

	rt.Bus.Start(ctx)
	rt.Audit.Start(ctx)
	defer rt.Audit.Close()
	rt.Config.Start(ctx)
	rt.Jobs.Start(ctx)
	defer rt.Jobs.Close()

	go func() {
		// Retention cleanup for soft-deleted applications/tables/fields, then the
		// daily repair of the relation snapshots against the edge table.
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			if _, err := rt.Data.PurgeExpired(ctx); err != nil && ctx.Err() == nil {
				log.WarnContext(ctx, "data retention purge failed", "error", err)
			}
			if _, err := rt.Link.Run(ctx); err != nil && ctx.Err() == nil {
				log.WarnContext(ctx, "relation repair failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	go func() {
		// Operation-log retention (history.retention_days). The record write
		// path only appends; this loop is the single place the log is trimmed.
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			if _, err := rt.Records.PurgeOperations(ctx); err != nil && ctx.Err() == nil {
				log.WarnContext(ctx, "operation retention purge failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	if migrationErr == nil {
		if _, berr := rt.Identity.Bootstrap(ctx, cfg.BootstrapUsername, cfg.BootstrapEmail, cfg.BootstrapPassword); berr != nil {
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
		Config: cfg, Log: log, Pool: pool, Bus: rt.Bus, Audit: rt.Audit, Alert: rt.Audit, Ready: ready,
		Authenticator: rt.Authenticator, PublicPaths: rt.PublicPaths(), Mount: rt.Mount,
		ExtraMiddleware: []func(http.Handler) http.Handler{rt.Config.RateLimit()},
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
	// Close the WebSocket sessions before waiting for the HTTP server: a
	// hijacked connection is not counted by Shutdown and its handler would
	// otherwise block the graceful path.
	rt.Collab.Close()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
