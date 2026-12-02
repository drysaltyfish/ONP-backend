// Package audit implements the append-only audit log, its query and export
// endpoints, and the aggregated alert store behind ports.AuditSink and
// ports.AlertSink.
//
// Wiring: build one Service, pass it to the server as both Audit and Alert,
// call Start to run the alert consumer and the daily retention job, mount it
// next to the other slices, and close it during shutdown. See
// docs/audit-alerts.md for the full composition example.
package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Deps is the audit service composition input.
type Deps struct {
	Pool      *pgxpool.Pool
	Log       *slog.Logger
	Clock     clock.Clock
	IDs       idgen.Generator
	Actions   *Registry
	Retention RetentionProvider
	// PurgeBatch caps rows removed per retention statement.
	PurgeBatch int
	// ExportMaxRows and ExportMaxBytes cap a synchronous CSV export.
	ExportMaxRows  int
	ExportMaxBytes int64
	// AlertQueueSize bounds the non-blocking alert queue.
	AlertQueueSize int
	// AlertBatchSize caps one alert flush transaction.
	AlertBatchSize int
	// CursorSecret signs the opaque cursors of the list endpoints. It is the
	// same deployment key the query slice uses; a nil key still signs and
	// verifies, so a single-slice composition keeps working.
	CursorSecret []byte
	// PageLimits resolves the tenant page cap of the audit and alert lists.
	// Nil keeps the protocol maximum, which is what a composition without the
	// configuration service gets.
	PageLimits pagination.LimitProvider
}

// Service implements ports.AuditSink and ports.AlertSink.
type Service struct {
	pool           *pgxpool.Pool
	log            *slog.Logger
	clock          clock.Clock
	ids            idgen.Generator
	actions        *Registry
	retention      RetentionProvider
	purgeBatch     int
	exportMaxRows  int
	exportMaxBytes int64
	pageLimits     pagination.LimitProvider
	codec          pagination.Codec

	queue      chan alertItem
	alertBatch int
	dropped    atomic.Uint64
	closed     atomic.Bool
	startOnce  sync.Once
	closeOnce  sync.Once
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

// New builds the service with production defaults for anything omitted.
//
// The database pool is required: every append, query and export of the slice
// writes through it, and the pool is constructor input with no dependency
// cycle, so a missing one fails here instead of becoming a request-time 500
// (ticket 39). The remaining Deps fields keep their documented defaults.
func New(d Deps) (*Service, error) {
	if d.Pool == nil {
		return nil, errors.New("audit: a database pool is required")
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	clk := clock.Or(d.Clock)
	ids := idgen.Or(d.IDs)
	actions := d.Actions
	if actions == nil {
		actions = DefaultRegistry()
	}
	queueSize := d.AlertQueueSize
	if queueSize <= 0 {
		queueSize = DefaultAlertQueue
	}
	batch := d.AlertBatchSize
	if batch <= 0 {
		batch = DefaultAlertBatch
	}
	s := &Service{
		pool: d.Pool, log: log, clock: clk, ids: ids, actions: actions,
		retention:      d.Retention,
		purgeBatch:     d.PurgeBatch,
		exportMaxRows:  d.ExportMaxRows,
		exportMaxBytes: d.ExportMaxBytes,
		pageLimits:     d.PageLimits,
		queue:          make(chan alertItem, queueSize),
		alertBatch:     batch,
		codec:          pagination.NewCodec(d.CursorSecret),
	}
	if s.purgeBatch <= 0 {
		s.purgeBatch = DefaultPurgeBatch
	}
	if s.exportMaxRows <= 0 {
		s.exportMaxRows = DefaultExportMaxRows
	}
	if s.exportMaxBytes <= 0 {
		s.exportMaxBytes = DefaultExportMaxBytes
	}
	return s, nil
}

// Start runs the alert consumer and the daily retention job. It is safe to
// call once; Close stops both.
func (s *Service) Start(ctx context.Context) {
	s.startOnce.Do(func() {
		child, cancel := context.WithCancel(ctx)
		s.cancel = cancel
		s.wg.Add(2)
		go s.consumeAlerts(child)
		go s.retentionLoop(child)
	})
}

// Close flushes queued alerts and stops background work.
func (s *Service) Close() {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		if s.cancel != nil {
			s.cancel()
		}
		s.wg.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.FlushAlerts(ctx)
	})
}

// Record implements ports.AuditSink: it appends one entry inside the
// caller's transaction so the audit row commits or rolls back with the
// business write.
func (s *Service) Record(ctx context.Context, tx pgx.Tx, ev ports.AuditEvent) error {
	if tx == nil {
		return fmt.Errorf("audit: caller transaction is required")
	}
	if ev.Action == "" {
		return fmt.Errorf("audit: action is required")
	}
	spec, ok := s.actions.Lookup(ev.Action)
	if !ok {
		return fmt.Errorf("audit: unregistered action %q", ev.Action)
	}
	if ev.ResourceType == "" {
		ev.ResourceType = spec.ResourceType
	}
	if ev.ResourceType != spec.ResourceType {
		return fmt.Errorf("audit: action %q belongs to resource %q, got %q", ev.Action, spec.ResourceType, ev.ResourceType)
	}
	if ev.TenantID == "" && !spec.AllowSystem {
		return fmt.Errorf("audit: action %q requires a tenant", ev.Action)
	}
	before, after, err := s.actions.Summarize(ev.Action, ev.Before, ev.After)
	if err != nil {
		return err
	}
	beforeJSON, err := marshalSummary(before)
	if err != nil {
		return fmt.Errorf("audit: encode before summary: %w", err)
	}
	afterJSON, err := marshalSummary(after)
	if err != nil {
		return fmt.Errorf("audit: encode after summary: %w", err)
	}
	if ev.At.IsZero() {
		ev.At = s.clock.Now()
	}
	if ev.RequestID == "" {
		ev.RequestID = reqctx.RequestID(ctx)
	}
	row := auditRow{
		ID: s.ids.New(), TenantID: ev.TenantID, ActorID: ev.ActorID,
		Action: ev.Action, ResourceType: ev.ResourceType, ResourceID: ev.ResourceID,
		Before: beforeJSON, After: afterJSON, RequestID: ev.RequestID, At: ev.At.UTC(),
	}
	if err := insertAudit(ctx, tx, row); err != nil {
		s.log.ErrorContext(ctx, "audit append failed",
			"action", ev.Action, "resource_type", ev.ResourceType, "request_id", ev.RequestID, "error", err)
		s.Emit(ctx, ports.AlertEvent{
			Level: "error", Source: SourceAuditWrite,
			Summary: "audit append failed for action " + ev.Action,
			Context: map[string]any{"action": ev.Action, "resource_type": ev.ResourceType},
		})
		return fmt.Errorf("audit: append entry: %w", err)
	}
	return nil
}

// CleanupAudit removes entries older than the configured retention in
// bounded batches and emits an alert when it fails.
func (s *Service) CleanupAudit(ctx context.Context) (CleanupResult, error) {
	days := s.RetentionDays()
	result := CleanupResult{RetentionDays: days}
	cutoff := s.clock.Now().AddDate(0, 0, -days)
	for {
		removed, err := purgeBefore(ctx, s.pool, cutoff, s.purgeBatch)
		if err != nil {
			s.log.ErrorContext(ctx, "audit retention cleanup failed",
				"retention_days", days, "error", err)
			s.Emit(ctx, ports.AlertEvent{
				Level: "error", Source: SourceAuditCleanup,
				Summary: "audit retention cleanup failed",
				Context: map[string]any{"retention_days": days},
			})
			return result, err
		}
		result.Deleted += removed
		result.Batches++
		if removed < s.purgeBatch || result.Batches >= maxPurgeBatches {
			break
		}
	}
	s.log.InfoContext(ctx, "audit retention cleanup finished",
		"deleted", result.Deleted, "batches", result.Batches, "retention_days", days)
	return result, nil
}

// RetentionDays resolves the effective retention, defaulting to 180 days.
func (s *Service) RetentionDays() int {
	if s.retention != nil {
		if days := s.retention.AuditRetentionDays(); days > 0 {
			return days
		}
	}
	return DefaultRetentionDays
}

func (s *Service) retentionLoop(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.CleanupAudit(ctx); err != nil {
				s.log.ErrorContext(ctx, "scheduled audit retention failed", "error", err)
			}
		}
	}
}

// Routes describes the audit and alert administration endpoints. The CSV
// export is a bare http.HandlerFunc, so it carries no Endpoint adapter. POST
// /admin/audit/exports stays unmounted until the M2 task framework; the router
// therefore answers 404 for it.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/admin/audit", httpx.Endpoint(s.handleListAudit)),
		httpx.Get("/admin/audit/export", s.handleExportAudit),
		httpx.Get("/admin/alerts", httpx.Endpoint(s.handleListAlerts)),
		httpx.Post("/admin/alerts/{alert_id}:ack", httpx.Endpoint(s.handleAckAlert)),
	}
}

func marshalSummary(value any) (json.RawMessage, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return raw, nil
}
