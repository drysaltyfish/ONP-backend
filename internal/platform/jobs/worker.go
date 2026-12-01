package jobs

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// attempt is the in-process handle of one execution. It carries the two things
// the worker cannot learn from the database: that a cancel was requested (as
// opposed to the process shutting down) and whether the lease was lost while the
// handler was still running. A lost attempt writes nothing: the row belongs to a
// newer attempt, and the only safe action left is to remove its own outputs.
type attempt struct {
	mu        sync.Mutex
	workerID  string
	cancelled bool
	lost      bool
	cancel    context.CancelFunc
	artifacts []string
}

// requestCancel stops the execution cooperatively.
func (a *attempt) requestCancel() {
	a.mu.Lock()
	a.cancelled = true
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// lose records that the attempt no longer owns its row and stops the handler.
func (a *attempt) lose() {
	a.mu.Lock()
	a.lost = true
	cancel := a.cancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// wasCancelled reports whether the cancellation came from the API.
func (a *attempt) wasCancelled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cancelled
}

// lostLease reports whether the attempt stopped owning its row.
func (a *attempt) lostLease() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lost
}

// addArtifact remembers one artifact of this attempt.
func (a *attempt) addArtifact(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.artifacts = append(a.artifacts, id)
}

// takeArtifacts returns and forgets the artifacts of this attempt.
func (a *attempt) takeArtifacts() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.artifacts
	a.artifacts = nil
	return out
}

// Run is the handle a handler works through: the job it executes, the identity
// of the execution, the lease that answers whether it still owns the row, and the
// output store of the attempt. The job input is Run.Job.Params.
type Run struct {
	Job Job

	svc     *Service
	ctx     context.Context
	att     *attempt
	lease   Lease
	staging Staging
}

// Context returns parent carrying the identity of this execution: the tenant and
// the actor of the job, and the job id as the request id. A handler uses it
// instead of rebuilding the identity from Run.Job: the worker context carries no
// request identity, and every hand-written reconstruction is one forgotten line
// away from an empty tenant.
func (r *Run) Context(parent context.Context) context.Context { return jobContext(parent, r.Job) }

// jobContext is the identity of one execution. It is shared by Run.Context and by
// the paths that run before a Run exists (a job type with no handler).
func jobContext(parent context.Context, job Job) context.Context {
	ctx := reqctx.WithTenantID(parent, job.TenantID)
	if job.CreatedBy != "" {
		ctx = reqctx.WithUserID(ctx, job.CreatedBy)
	}
	// The job id is the request id of a background execution: the one identifier
	// an operator can correlate the logs, the audit rows and the record
	// operations of this attempt with.
	return reqctx.WithRequestID(ctx, job.ID)
}

// Lease is the ownership handle of this attempt.
func (r *Run) Lease() Lease { return r.lease }

// KeepStaging connects the lifecycle of the input bytes this attempt consumes to
// the terminal outcome of the attempt. The framework calls the release only after
// the terminal write succeeded, so only the owner of the row decides what happens
// to the input.
func (r *Run) KeepStaging(s Staging) { r.staging = s }

// Progress records how far the job got. A cancelled or a lease-lost attempt
// reports the cancellation instead of writing a progress the job will not reach.
func (r *Run) Progress(percent int, phase string) error {
	if r.att.wasCancelled() || r.att.lostLease() {
		return context.Canceled
	}
	return r.lease.Progress(r.ctx, percent, phase)
}

// Artifact stores one output of the job and records it for the caller. The
// bytes are streamed to disk; a cancelled attempt refuses to start a new one.
func (r *Run) Artifact(ctx context.Context, in ArtifactInput) (Artifact, error) {
	if err := ctx.Err(); err != nil {
		return Artifact{}, err
	}
	if r.att.wasCancelled() || r.att.lostLease() {
		return Artifact{}, context.Canceled
	}
	artifact, err := r.svc.storeArtifact(ctx, r.Job, in)
	if err != nil {
		return Artifact{}, err
	}
	r.att.addArtifact(artifact.ID)
	return artifact, nil
}

// workerLoop claims and executes jobs until the service stops.
func (s *Service) workerLoop(ctx context.Context) {
	defer s.wg.Done()
	workerID := s.ids.New()
	for {
		if ctx.Err() != nil {
			return
		}
		job, ok, err := claimNext(ctx, s.pool, workerID, s.clock.Now().UTC(), s.lease, s.tenantConcurrency)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.log.ErrorContext(ctx, "job claim failed", "error", err)
			if !s.sleep(ctx, s.poll) {
				return
			}
			continue
		}
		if !ok {
			if !s.sleep(ctx, s.poll) {
				return
			}
			continue
		}
		s.execute(ctx, workerID, job)
	}
}

// sleep waits d or until the service stops; it reports whether it should keep
// running.
func (s *Service) sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// execute runs one claimed job to a terminal state.
func (s *Service) execute(parent context.Context, workerID string, job Job) {
	handler, ok := s.handlerFor(job.Type)
	if !ok {
		s.failWithoutHandler(parent, workerID, job)
		return
	}
	runCtx, cancel := context.WithCancel(parent)
	att := &attempt{cancel: cancel, workerID: workerID}
	lease := s.leaseFactory(job, workerID, att)
	s.track(job.ID, att)
	defer func() {
		s.untrack(job.ID)
		cancel()
	}()

	heartbeatCtx, stopHeartbeat := context.WithCancel(parent)
	defer stopHeartbeat()
	go s.heartbeat(heartbeatCtx, lease, att)

	run := &Run{Job: job, svc: s, ctx: runCtx, att: att, lease: lease}
	result, err := invoke(handler, runCtx, run)
	stopHeartbeat()

	// The terminal write and the cleanup carry the identity of the job, never the
	// request-shaped context a handler built for its own work.
	ctx := run.Context(parent)
	now := s.clock.Now().UTC()
	switch {
	case att.lostLease():
		// A newer attempt owns the row: this attempt writes no terminal state and
		// releases no staged input (the newer attempt re-runs it). Its own
		// artifacts are still removed so they cannot become the job output.
		s.log.WarnContext(ctx, "job attempt lost its lease; its result is discarded", "job_id", job.ID)
		s.discardArtifacts(ctx, job, lease)
	case att.wasCancelled():
		s.discardArtifacts(ctx, job, lease)
		s.release(ctx, run, lease, Outcome{
			Status: StatusCancelled, Progress: 100, Phase: "cancelled", FinishedAt: now,
		})
	case parent.Err() != nil:
		// The process is shutting down. The job stays running on purpose: its
		// lease expires and the next process recovers it.
		s.log.InfoContext(ctx, "job left running because the service is stopping", "job_id", job.ID)
	case err != nil:
		s.discardArtifacts(ctx, job, lease)
		s.release(ctx, run, lease, Outcome{
			Status: StatusFailed, Progress: 100, Phase: "failed", Error: jobErrorOf(err), FinishedAt: now,
		})
	default:
		s.release(ctx, run, lease, Outcome{
			Status: StatusSucceeded, Progress: 100, Phase: "succeeded", Result: result, FinishedAt: now,
		})
	}
}

// release writes the terminal outcome of an attempt and, once the row is
// confirmed as this attempt own, releases the staged input with the same fact.
func (s *Service) release(ctx context.Context, run *Run, lease Lease, outcome Outcome) {
	err := lease.Release(ctx, outcome)
	if errors.Is(err, ErrLeaseLost) {
		s.log.WarnContext(ctx, "job finish ignored because the attempt lost its lease", "job_id", run.Job.ID)
		return
	}
	if err != nil {
		s.log.ErrorContext(ctx, "job finish failed", "job_id", run.Job.ID, "error", err)
		return
	}
	if run.staging == nil {
		return
	}
	if err := run.staging.Release(ctx, outcome); err != nil {
		s.log.ErrorContext(ctx, "job staging input could not be released", "job_id", run.Job.ID, "error", err)
	}
}

// discardArtifacts removes the outputs of an attempt that must not leave a
// downloadable result behind (a failed, cancelled or lease-lost attempt). A
// removal failure is an operational fault, not a note: the bytes and the row are
// what the caller was promised are gone.
func (s *Service) discardArtifacts(ctx context.Context, job Job, lease Lease) {
	if err := lease.Artifacts().DiscardAll(ctx); err != nil {
		s.log.ErrorContext(ctx, "failed to remove the artifact of an unsuccessful attempt",
			"job_id", job.ID, "error", err)
	}
}

// heartbeat renews the lease of one running job until it stops or loses it.
func (s *Service) heartbeat(ctx context.Context, lease Lease, att *attempt) {
	interval := s.lease / 3
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := lease.Renew(ctx)
			switch {
			case err == nil:
			case errors.Is(err, ErrLeaseLost):
				// The sweep recovered the job: this attempt no longer owns it.
				s.log.WarnContext(ctx, "job lease lost", "error", err)
				att.lose()
				return
			default:
				s.log.WarnContext(ctx, "job lease renewal failed", "error", err)
				// A renewal that failed for another reason may still be a lost
				// row (the database said "no" twice): ask explicitly instead of
				// keeping a worker that will never own the row again.
				if owned, ownErr := lease.Owned(ctx); ownErr == nil && !owned {
					att.lose()
					return
				}
			}
		}
	}
}

// invoke runs a handler, converting a panic into an error so one broken handler
// cannot take the worker down.
func invoke(handler Handler, ctx context.Context, run *Run) (result map[string]any, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = errs.New("internal.error", http.StatusInternalServerError, "job handler panicked")
		}
	}()
	return handler(ctx, run)
}

// failWithoutHandler fails a job whose type has no handler in this process,
// which is what a restart without the feature package looks like.
func (s *Service) failWithoutHandler(parent context.Context, workerID string, job Job) {
	ctx := jobContext(parent, job)
	s.log.ErrorContext(ctx, "job type has no registered handler", "job_id", job.ID, "type", string(job.Type))
	att := &attempt{}
	lease := s.leaseFactory(job, workerID, att)
	run := &Run{Job: job, svc: s, ctx: ctx, att: att, lease: lease}
	s.release(ctx, run, lease, Outcome{
		Status: StatusFailed, Progress: 100, Phase: "failed", FinishedAt: s.clock.Now().UTC(),
		Error: &JobError{
			Code:    "job.handler_unavailable",
			Message: "no handler is registered for job type " + string(job.Type),
		},
	})
}

// auditAction maps a terminal status onto the registered audit action.
func auditAction(status Status) string {
	switch status {
	case StatusSucceeded:
		return "job.succeed"
	case StatusCancelled:
		return "job.cancel"
	default:
		return "job.fail"
	}
}

// auditPayload is the explainable summary of a finished job.
func auditPayload(job Job, jobErr *JobError) map[string]any {
	payload := map[string]any{
		"type": string(job.Type), "status": string(job.Status), "attempt": job.Attempt,
	}
	if jobErr != nil {
		payload["error"] = jobErr.Code
	}
	return payload
}

// jobErrorOf turns a handler error into the recorded job failure.
func jobErrorOf(err error) *JobError {
	if apiErr, ok := errs.As(err); ok {
		return &JobError{Code: apiErr.Code, Message: truncate(apiErr.Message, 500)}
	}
	if errors.Is(err, context.Canceled) {
		return &JobError{Code: "job.cancelled", Message: "the job was cancelled"}
	}
	return &JobError{Code: "job.failed", Message: truncate(err.Error(), 500)}
}

// truncate bounds a recorded message.
func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return strings.ToValidUTF8(value[:limit], "")
}
