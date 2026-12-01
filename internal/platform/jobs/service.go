package jobs

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Defaults of the job framework. They are constants, not configuration keys,
// except where the ticket names a key: the worker count and the per-tenant
// concurrency are configuration, the retention windows are not.
const (
	// DefaultMaxAttempts is how many executions a job may take before it stays
	// failed. It bounds both the lease recovery and the manual retry.
	DefaultMaxAttempts = 3
	// JobRetention is how long a job record (and its remaining artifacts) is
	// kept after it was created.
	JobRetention = 30 * 24 * time.Hour
	// ArtifactRetention is the download window of a produced artifact.
	ArtifactRetention = 7 * 24 * time.Hour
	// DefaultLease is the worker lease length; the heartbeat renews it every
	// third of that, so a crashed worker is recovered within one lease.
	DefaultLease = 30 * time.Second
	// DefaultPollInterval is how often an idle worker looks for a job.
	DefaultPollInterval = 250 * time.Millisecond
	// DefaultMaintenanceInterval is how often the sweep recovers leases and
	// expires artifacts and jobs.
	DefaultMaintenanceInterval = 30 * time.Second
	// sweepBatch bounds one maintenance pass so a large backlog never turns
	// into one enormous transaction.
	sweepBatch = 100
	// DefaultWorkers is the worker count when jobs.workers is not configured.
	DefaultWorkers = 2
	// DefaultTenantConcurrency is the per-tenant cap when
	// jobs.tenant_concurrency is not configured: one tenant cannot occupy the
	// whole pool.
	DefaultTenantConcurrency = 1
)

// Configuration keys the framework reads. They are declared here and
// registered by configsvc, so the strings have one owner.
const (
	// KeyWorkers is the number of worker goroutines of the process.
	KeyWorkers = "jobs.workers"
	// KeyTenantConcurrency is how many jobs of one tenant may run at once.
	KeyTenantConcurrency = "jobs.tenant_concurrency"
)

// Limits supplies the worker limits. configsvc.Limits satisfies it.
type Limits interface {
	Limit(tenantID, key string) int64
}

// Deps is the composition input of the job framework.
type Deps struct {
	Pool *pgxpool.Pool
	// Log, Clock and IDs are injectable for deterministic replay.
	Log   *slog.Logger
	Clock clock.Clock
	IDs   idgen.Generator
	// Audit receives the job events inside the business transaction.
	Audit ports.AuditSink
	// Limits reads jobs.workers and jobs.tenant_concurrency. A nil value keeps
	// the documented defaults.
	Limits Limits
	// Dir is the artifact root; empty falls back to ArtifactDir(Dir).
	Dir string
	// Lease, PollInterval and MaintenanceInterval default to the constants
	// above. They are construction-time inputs because changing them while
	// workers run would change the meaning of an in-flight lease.
	Lease               time.Duration
	PollInterval        time.Duration
	MaintenanceInterval time.Duration
}

// Service is the job framework.
type Service struct {
	pool    *pgxpool.Pool
	log     *slog.Logger
	clock   clock.Clock
	ids     idgen.Generator
	auditor ports.Auditor
	limits  Limits
	dir     string

	lease       time.Duration
	poll        time.Duration
	maintenance time.Duration

	mu       sync.Mutex
	handlers map[Kind]Handler
	attempts map[string]*attempt
	started  bool
	closed   bool
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	once     sync.Once
}

// New builds the service with production defaults for anything omitted.
func New(d Deps) *Service {
	clk := clock.Or(d.Clock)
	ids := idgen.Or(d.IDs)
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	lease := d.Lease
	if lease <= 0 {
		lease = DefaultLease
	}
	poll := d.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	maintenance := d.MaintenanceInterval
	if maintenance <= 0 {
		maintenance = DefaultMaintenanceInterval
	}
	return &Service{
		pool: d.Pool, log: log, clock: clk, ids: ids,
		auditor: ports.NewAuditor(ports.AuditOr(d.Audit, log), clk, log),
		limits:  d.Limits,
		dir:     ArtifactDir(d.Dir),
		lease:   lease, poll: poll, maintenance: maintenance,
		handlers: make(map[Kind]Handler),
		attempts: make(map[string]*attempt),
	}
}

// Handler executes one attempt of a job type. Returning an error marks the
// attempt failed; ctx is cancelled when the caller asks to cancel the job, so a
// handler must check it between units of work and roll its own transaction
// back.
type Handler func(ctx context.Context, run *Run) (map[string]any, error)

// Register installs the handler of one job type. It is called once at
// composition time, before Start; registering again replaces the handler.
func (s *Service) Register(kind Kind, handler Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[kind] = handler
}

// handlerFor returns the handler of one kind.
func (s *Service) handlerFor(kind Kind) (Handler, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	handler, ok := s.handlers[kind]
	return handler, ok
}

// SubmitInput is one request to run a job.
type SubmitInput struct {
	Type Kind
	// Params is the job's input, stored as jsonb and handed to the handler
	// unchanged through Run.Job.Params.
	Params map[string]any
	// MaxAttempts defaults to DefaultMaxAttempts.
	MaxAttempts int
}

// Submit queues one job for the caller's tenant and records the submission
// inside the same transaction. It does not run the job: a worker claims it.
func (s *Service) Submit(ctx context.Context, in SubmitInput) (Job, error) {
	tenant := tenantOf(ctx)
	if tenant == "" {
		return Job{}, errors.New("jobs: submit requires a tenant")
	}
	if !in.Type.Valid() {
		return Job{}, errs.WithDetails(errs.Invalid("unknown job type"), map[string]any{
			"field": "type", "reason": "must be one of import, export, audit_export, table_restore, search_reindex",
		})
	}
	maxAttempts := in.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = DefaultMaxAttempts
	}
	if maxAttempts < 1 {
		return Job{}, errs.WithDetails(errs.Invalid("max_attempts must be at least 1"), map[string]any{"field": "max_attempts"})
	}
	now := s.clock.Now().UTC()
	job := Job{
		ID: s.ids.New(), TenantID: tenant, CreatedBy: reqctx.UserID(ctx),
		Type: in.Type, Status: StatusPending, Params: in.Params,
		Phase: "queued", MaxAttempts: maxAttempts,
		CreatedAt: now, ExpiresAt: now.Add(JobRetention),
	}
	err := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := insertJob(ctx, tx, job); err != nil {
			return err
		}
		return s.auditor.Record(ctx, tx, ports.AuditEvent{
			Action: "job.submit", ResourceType: "job", ResourceID: job.ID,
			After: map[string]any{"type": string(job.Type), "max_attempts": job.MaxAttempts},
		})
	})
	if err != nil {
		return Job{}, err
	}
	return job, nil
}

// Get returns one job of the caller's tenant.
func (s *Service) Get(ctx context.Context, id string) (Job, error) {
	job, err := getJob(ctx, s.pool, tenantOf(ctx), id)
	if err != nil {
		return Job{}, err
	}
	return s.decorate(ctx, job), nil
}

// Cancel asks to stop a job. A pending job is cancelled at once. A running job
// is asked to stop cooperatively: the status stays running until its handler
// returns, because the handler must first roll its own work back. A job that
// already finished cannot be cancelled.
func (s *Service) Cancel(ctx context.Context, id string) (Job, error) {
	job, err := getJob(ctx, s.pool, tenantOf(ctx), id)
	if err != nil {
		return Job{}, err
	}
	switch job.Status {
	case StatusPending:
		var cancelled Job
		err := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
			row, ok, err := cancelPending(ctx, tx, id, s.clock.Now().UTC())
			if err != nil {
				return err
			}
			if !ok {
				return errJobNotCancellable(job.Status)
			}
			cancelled = row
			return s.auditor.Record(ctx, tx, ports.AuditEvent{
				Action: "job.cancel", ResourceType: "job", ResourceID: id,
				Before: map[string]any{"status": string(job.Status)},
				After:  map[string]any{"status": string(row.Status)},
			})
		})
		if err != nil {
			return Job{}, err
		}
		return s.decorate(ctx, cancelled), nil
	case StatusRunning:
		ok, err := requestCancel(ctx, s.pool, id)
		if err != nil {
			return Job{}, err
		}
		if !ok {
			return Job{}, errJobNotCancellable(job.Status)
		}
		if att := s.attemptFor(id); att != nil {
			att.requestCancel()
		} else {
			// The job is running under another worker (or a worker that
			// already stopped renewing). Only the worker that owns the lease
			// can stop the execution; the request is left in phase so an
			// operator sees why the job is not stopping.
			s.log.WarnContext(ctx, "cancel requested for a job this worker does not own", "job_id", id)
			return Job{}, errJobNotCancellable(job.Status)
		}
		reloaded, err := getJob(ctx, s.pool, tenantOf(ctx), id)
		if err != nil {
			return Job{}, err
		}
		return s.decorate(ctx, reloaded), nil
	default:
		return Job{}, errJobNotCancellable(job.Status)
	}
}

// Retry queues a new attempt of a failed job. The original row is left exactly
// as it is: the history of an execution is never rewritten, so a retry is a new
// job that carries the previous attempt count.
func (s *Service) Retry(ctx context.Context, id string) (Job, error) {
	original, err := getJob(ctx, s.pool, tenantOf(ctx), id)
	if err != nil {
		return Job{}, err
	}
	if original.Status != StatusFailed || original.Attempt >= original.MaxAttempts {
		return Job{}, errJobNotRetryable(original.Status, original.Attempt, original.MaxAttempts)
	}
	now := s.clock.Now().UTC()
	next := Job{
		ID: s.ids.New(), TenantID: original.TenantID, CreatedBy: original.CreatedBy,
		Type: original.Type, Status: StatusPending, Params: original.Params,
		Phase: "queued", Attempt: original.Attempt, MaxAttempts: original.MaxAttempts,
		CreatedAt: now, ExpiresAt: now.Add(JobRetention),
	}
	err = db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := insertJob(ctx, tx, next); err != nil {
			return err
		}
		return s.auditor.Record(ctx, tx, ports.AuditEvent{
			Action: "job.submit", ResourceType: "job", ResourceID: next.ID,
			After: map[string]any{
				"type": string(next.Type), "max_attempts": next.MaxAttempts,
				"retry_of": original.ID, "attempt": next.Attempt,
			},
		})
	})
	if err != nil {
		return Job{}, err
	}
	return next, nil
}

// decorate fills the derived download URL of a job.
func (s *Service) decorate(ctx context.Context, job Job) Job {
	if artifact, ok, err := firstArtifact(ctx, s.pool, job.ID); err == nil && ok {
		job.DownloadURL = artifactContentPath(artifact.ID)
	}
	return job
}

// decorateArtifact fills the derived download URL of an artifact.
func (s *Service) decorateArtifact(artifact Artifact) Artifact {
	artifact.DownloadURL = artifactContentPath(artifact.ID)
	return artifact
}

// artifactContentPath is the public path of the artifact content endpoint.
func artifactContentPath(artifactID string) string {
	return "/v1/artifacts/" + artifactID + "/content"
}

// tenantOf is the tenant of the caller's request context.
func tenantOf(ctx context.Context) string { return reqctx.TenantID(ctx) }

// Start launches the worker pool and the maintenance sweep. It is idempotent
// and non-blocking; Close stops everything.
func (s *Service) Start(ctx context.Context) {
	s.once.Do(func() {
		child, cancel := context.WithCancel(ctx)
		s.mu.Lock()
		s.started = true
		s.cancel = cancel
		workers := s.workerCount()
		s.mu.Unlock()
		s.wg.Add(workers + 1)
		for i := 0; i < workers; i++ {
			go s.workerLoop(child)
		}
		go s.maintenanceLoop(child)
	})
}

// Close stops the workers and the sweep. A job that is executing when the
// service stops is left running on purpose: its lease expires and the next
// process recovers it, which is exactly the crashed-worker path.
func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

// workerCount is the configured number of workers.
func (s *Service) workerCount() int {
	workers := DefaultWorkers
	if s.limits != nil {
		if configured := int(s.limits.Limit("", KeyWorkers)); configured > 0 {
			workers = configured
		}
	}
	return workers
}

// tenantConcurrency is the configured per-tenant concurrency.
func (s *Service) tenantConcurrency(tenantID string) int {
	value := DefaultTenantConcurrency
	if s.limits != nil {
		if configured := int(s.limits.Limit(tenantID, KeyTenantConcurrency)); configured > 0 {
			value = configured
		}
	}
	return value
}

// attemptFor returns the in-flight attempt of one job, if this process owns it.
func (s *Service) attemptFor(id string) *attempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts[id]
}

// track registers the in-flight attempt of one job.
func (s *Service) track(id string, att *attempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts[id] = att
}

// untrack removes the in-flight attempt of one job.
func (s *Service) untrack(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.attempts, id)
}
