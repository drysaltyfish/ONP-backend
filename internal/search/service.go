package search

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// rebuildMarker is the stored search model of a tenant whose index is being
	// rebuilt. While it is stored the gate answers 409, so no search reads a
	// half-built index (spec D7.3); a failed rebuild leaves it in place, which is
	// the fail-closed state an operator sees in GET /v1/admin/config.
	rebuildMarker = "pending"

	// enqueueCooldown keeps a broken index from submitting a rebuild job on every
	// search: the automatic enqueue is attempted at most once per cooldown.
	enqueueCooldown = time.Minute
	// startupCheckLimit bounds how many tenants one startup self check queues.
	startupCheckLimit = 100
	// systemActor is the audit actor of a rebuild no administrator asked for.
	systemActor = "system"
	// scopeTenantAdmin is the scope the configuration write of the model uses.
	scopeTenantAdmin = "tenant_admin"
	// scopePlatformAdmin gates the manual reindex endpoint.
	scopePlatformAdmin = "platform_admin"
)

// JobRunner is the task framework the rebuild runs on (jobs.Service).
type JobRunner interface {
	Submit(ctx context.Context, in jobs.SubmitInput) (jobs.Job, error)
	Get(ctx context.Context, id string) (jobs.Job, error)
	Register(kind jobs.Kind, handler jobs.Handler)
}

// Deps is the composition input of the search service.
type Deps struct {
	Pool      *pgxpool.Pool
	Log       *slog.Logger
	Clock     clock.Clock
	Tokenizer *Tokenizer
	Index     *Index
	Jobs      JobRunner
	Config    *configsvc.Service
	Audit     ports.AuditSink
	Alert     ports.AlertSink
}

// Service owns the token space of the process and the derived index of it: the
// per-tenant model version, the readiness gate of the search endpoint and the
// rebuild job.
type Service struct {
	pool      *pgxpool.Pool
	log       *slog.Logger
	clock     clock.Clock
	tokenizer *Tokenizer
	index     *Index
	jobs      JobRunner
	config    *configsvc.Service
	auditor   ports.Auditor
	alert     ports.AlertSink

	mu sync.Mutex
	// pending remembers the rebuild job this process submitted per tenant, so a
	// repeated manual trigger and the automatic trigger share one job instead of
	// queueing a second identical rebuild.
	pending map[string]string
}

// New builds the search service. A missing tokenizer or configuration store is a
// construction error: search has no correct fallback.
func New(d Deps) (*Service, error) {
	if d.Pool == nil {
		return nil, errors.New("search: a database pool is required")
	}
	if d.Tokenizer == nil {
		return nil, errors.New("search: the tokenizer is required")
	}
	if d.Config == nil {
		return nil, errors.New("search: the configuration service is required")
	}
	if d.Jobs == nil {
		return nil, errors.New("search: the job framework is required")
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	clk := clock.Or(d.Clock)
	index := d.Index
	if index == nil {
		built, err := NewIndex(d.Tokenizer, clk)
		if err != nil {
			return nil, err
		}
		index = built
	}
	alert := ports.AlertOr(d.Alert, log)
	svc := &Service{
		pool: d.Pool, log: log, clock: clk, tokenizer: d.Tokenizer, index: index,
		jobs: d.Jobs, config: d.Config,
		auditor: ports.NewAuditor(ports.AuditOr(d.Audit, log), clk, log),
		alert:   alert,
		pending: make(map[string]string),
	}
	// The rebuild is a task like every other bulk operation: the endpoint and
	// the worker are one capability, so the handler is registered here.
	d.Jobs.Register(jobs.KindSearchReindex, svc.handleRebuildJob)
	return svc, nil
}

// Model is the token space of this process. The endpoint and the rebuild both
// report it, so an operator can compare it with the stored per-tenant value.
func (s *Service) Model() string { return s.tokenizer.Model() }

// QueryTokens segments one query into the search terms of the request.
func (s *Service) QueryTokens(query string) []string { return s.tokenizer.QueryTokens(query) }

// Fragments locates the terms in one stored text value for the response. It is
// the query slice's Searcher seam, so the fragmentation stays inside this
// package and its parameters stay the response bounds.
func (s *Service) Fragments(text string, terms []string) []string {
	return fragments(text, terms, highlightRadius, highlightMaxFragments)
}

// IndexRecord implements records.SearchIndex.
func (s *Service) IndexRecord(ctx context.Context, q db.Querier, tableID, recordID string,
	fields []data.Field, cellData map[string]any, at time.Time) error {
	return s.index.IndexRecord(ctx, q, tableID, recordID, fields, cellData, at)
}

// DropRecord implements records.SearchIndex.
func (s *Service) DropRecord(ctx context.Context, q db.Querier, tableID, recordID string) error {
	return s.index.DropRecord(ctx, q, tableID, recordID)
}

// Gate reports whether the tenant index may be searched. A tenant whose stored
// model differs from the running one is refused with 409 and a rebuild is made
// sure of: the stored value says the index was built by another tokenizer, and
// answering from it would mix two token spaces (spec D7.3).
//
// An empty stored value means the tenant never needed a rebuild (migration 0018
// marks only the tenants that already had records), so a fresh tenant is ready:
// every write since the index existed is indexed in its own transaction.
func (s *Service) Gate(ctx context.Context, tenantID string) error {
	if tenantID == "" {
		return nil
	}
	stored := s.storedModel(tenantID)
	current := s.tokenizer.Model()
	if stored == "" || stored == current {
		return nil
	}
	if err := s.ensureRebuildJob(ctx, tenantID, reqctx.UserID(ctx), "gate"); err != nil {
		// A rebuild that cannot be queued must not turn a read into a 500: the
		// answer is still the documented 409, and the operator sees the alert.
		s.log.WarnContext(ctx, "search rebuild could not be queued", "tenant_id", tenantID, "error", err)
		s.alert.Emit(ctx, ports.AlertEvent{
			TenantID: tenantID, Level: "warn", Source: "search.reindex",
			Summary: "the search index of a tenant is stale but its rebuild could not be queued",
			Context: map[string]any{"stored_model": stored, "current_model": current, "error": err.Error()},
		})
	}
	return ErrReindexRequired(stored, current)
}

// ErrReindexRequired is the 409 of a search on a stale index.
func ErrReindexRequired(stored, current string) *errs.Error {
	e := errs.Conflict("search.reindex_required", "the search index must be rebuilt before it can be searched")
	e.Details = map[string]any{"stored_model": stored, "current_model": current}
	return e
}

// storedModel is the model version stored for one tenant ("" when the tenant
// never needed a rebuild; see migration 0018).
func (s *Service) storedModel(tenantID string) string {
	return s.config.Snapshot(tenantID).String(configsvc.KeySearchModel)
}

// setModel stores the model version of one tenant through the configuration
// service, so the value is versioned, audited and broadcast like every other
// configuration write.
func (s *Service) setModel(ctx context.Context, tenantID, actor, value string) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if actor == "" {
		actor = systemActor
	}
	_, err = s.config.SetTenant(ctx, configsvc.Actor{
		UserID: actor, TenantID: tenantID, Scopes: []string{scopeTenantAdmin},
	}, tenantID, []configsvc.Item{{Key: configsvc.KeySearchModel, Value: raw}})
	return err
}

// submitReindex queues one rebuild for a tenant, or returns the job this process
// already has in flight for it.
func (s *Service) submitReindex(ctx context.Context, tenantID, actor, reason string) (jobs.Job, error) {
	if job, found := s.liveJob(ctx, tenantID); found {
		return job, nil
	}
	if actor == "" {
		actor = systemActor
	}
	submitCtx := reqctx.WithTenantID(ctx, tenantID)
	submitCtx = reqctx.WithUserID(submitCtx, actor)
	job, err := s.jobs.Submit(submitCtx, jobs.SubmitInput{
		Type:   jobs.KindSearchReindex,
		Params: map[string]any{"reason": reason, "actor_id": actor},
	})
	if err != nil {
		return jobs.Job{}, err
	}
	s.mu.Lock()
	s.pending[tenantID] = job.ID
	s.mu.Unlock()
	return job, nil
}

// ensureRebuildJob makes sure a stale index is rebuilt without turning every
// search into a new job: one live job per tenant and at most one automatic
// attempt per cooldown.
func (s *Service) ensureRebuildJob(ctx context.Context, tenantID, actor, reason string) error {
	if _, found := s.liveJob(ctx, tenantID); found {
		return nil
	}
	recent, err := s.recentJob(ctx, tenantID)
	if err != nil {
		return err
	}
	if recent {
		return nil
	}
	_, err = s.submitReindex(ctx, tenantID, actor, reason)
	return err
}

// liveJob returns the rebuild job this process submitted for a tenant while it
// is still pending or running.
func (s *Service) liveJob(ctx context.Context, tenantID string) (jobs.Job, bool) {
	s.mu.Lock()
	id := s.pending[tenantID]
	s.mu.Unlock()
	if id == "" {
		return jobs.Job{}, false
	}
	job, err := s.jobs.Get(reqctx.WithTenantID(ctx, tenantID), id)
	if err != nil || job.Status.Terminal() {
		s.mu.Lock()
		if s.pending[tenantID] == id {
			delete(s.pending, tenantID)
		}
		s.mu.Unlock()
		return jobs.Job{}, false
	}
	return job, true
}

// recentJob reports whether a rebuild of the tenant was submitted within the
// cooldown window.
func (s *Service) recentJob(ctx context.Context, tenantID string) (bool, error) {
	var exists bool
	threshold := s.clock.Now().UTC().Add(-enqueueCooldown)
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jobs
		WHERE tenant_id = $1 AND type = $2 AND created_at > $3)`,
		tenantID, string(jobs.KindSearchReindex), threshold).Scan(&exists)
	return exists, err
}

// StartupCheck queues a rebuild for every tenant whose stored model differs
// from the running one, so an upgrade or a tokenizer change rebuilds without
// waiting for the first search of that tenant (spec D7.3). It never fails the
// composition: a database that cannot be read is logged by the caller.
func (s *Service) StartupCheck(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT t.id FROM tenants t
		JOIN configs c ON c.scope = $2 AND c.tenant_id = t.id AND c.key = $3
		WHERE t.status = $4 AND c.value <> to_jsonb($1::text) ORDER BY t.id LIMIT $5`,
		s.tokenizer.Model(), configsvc.ScopeTenant, configsvc.KeySearchModel, "active", startupCheckLimit)
	if err != nil {
		return err
	}
	defer rows.Close()
	tenants, err := scanIDs(rows)
	if err != nil {
		return err
	}
	queued := 0
	for _, tenantID := range tenants {
		if err := s.ensureRebuildJob(ctx, tenantID, systemActor, "startup"); err != nil {
			s.log.WarnContext(ctx, "startup search rebuild could not be queued", "tenant_id", tenantID, "error", err)
			continue
		}
		queued++
	}
	if queued > 0 {
		s.log.InfoContext(ctx, "search index rebuild queued at startup", "tenants", queued)
	}
	return nil
}

// scanIDs collects one text column into a slice.
func scanIDs(rows pgx.Rows) ([]string, error) {
	return db.Collect(rows, func(row pgx.Rows) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
}
