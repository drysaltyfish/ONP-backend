package jobs

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

// attempt is the in-process handle of one execution. It carries the two things
// the worker cannot learn from the database: that a cancel was requested (as
// opposed to the process shutting down) and which artifacts this attempt
// produced, so a failed or cancelled attempt can remove them.
type attempt struct {
	mu        sync.Mutex
	cancelled bool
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

// wasCancelled reports whether the cancellation came from the API.
func (a *attempt) wasCancelled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cancelled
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

// Run is the handle a handler works through: it reports progress and stores
// the outputs of the job. The job's input is Run.Job.Params.
type Run struct {
	Job Job

	svc *Service
	ctx context.Context
	att *attempt
}

// Progress records how far the job got. A cancelled attempt reports the
// cancellation instead of writing a progress the job will not reach.
func (r *Run) Progress(percent int, phase string) error {
	if r.att.wasCancelled() {
		return context.Canceled
	}
	return setProgress(r.ctx, r.svc.pool, r.Job.ID, r.Job.WorkerID, percent, phase)
}

// Artifact stores one output of the job and records it for the caller. The
// bytes are streamed to disk; a cancelled attempt refuses to start a new one.
func (r *Run) Artifact(ctx context.Context, in ArtifactInput) (Artifact, error) {
	if err := ctx.Err(); err != nil {
		return Artifact{}, err
	}
	if r.att.wasCancelled() {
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
		s.failWithoutHandler(parent, job)
		return
	}
	runCtx, cancel := context.WithCancel(parent)
	att := &attempt{cancel: cancel}
	s.track(job.ID, att)
	defer func() {
		s.untrack(job.ID)
		cancel()
	}()

	heartbeatCtx, stopHeartbeat := context.WithCancel(parent)
	defer stopHeartbeat()
	go s.heartbeat(heartbeatCtx, job.ID, workerID, att)

	run := &Run{Job: job, svc: s, ctx: runCtx, att: att}
	result, err := invoke(handler, runCtx, run)
	stopHeartbeat()

	now := s.clock.Now().UTC()
	switch {
	case att.wasCancelled():
		s.discardArtifacts(parent, att)
		s.finish(parent, job, StatusCancelled, finishSet{Progress: 100, Phase: "cancelled", FinishedAt: now})
	case parent.Err() != nil:
		// The process is shutting down. The job stays running on purpose: its
		// lease expires and the next process recovers it.
		s.log.InfoContext(parent, "job left running because the service is stopping", "job_id", job.ID)
	case err != nil:
		s.discardArtifacts(parent, att)
		s.finish(parent, job, StatusFailed, finishSet{
			Progress: 100, Phase: "failed", Error: jobErrorOf(err), FinishedAt: now,
		})
	default:
		s.finish(parent, job, StatusSucceeded, finishSet{
			Progress: 100, Phase: "succeeded", Result: result, FinishedAt: now,
		})
	}
}

// heartbeat renews the lease of one running job until it stops or loses it.
func (s *Service) heartbeat(ctx context.Context, jobID, workerID string, att *attempt) {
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
			ok, err := extendLease(ctx, s.pool, jobID, workerID, s.clock.Now().UTC().Add(s.lease))
			if err != nil {
				s.log.WarnContext(ctx, "job lease renewal failed", "job_id", jobID, "error", err)
				continue
			}
			if !ok {
				// The sweep recovered the job: this attempt no longer owns it.
				s.log.WarnContext(ctx, "job lease lost", "job_id", jobID)
				att.cancel()
				return
			}
		}
	}
}

// invoke runs a handler, converting a panic into an error so one broken
// handler cannot take the worker down.
func invoke(handler Handler, ctx context.Context, run *Run) (result map[string]any, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = errs.New("internal.error", http.StatusInternalServerError, "job handler panicked")
		}
	}()
	return handler(ctx, run)
}

// finish records a terminal status and its audit entry in one transaction.
func (s *Service) finish(ctx context.Context, job Job, status Status, set finishSet) {
	if !canTransition(StatusRunning, status) {
		s.log.ErrorContext(ctx, "illegal job transition", "job_id", job.ID, "to", string(status))
		return
	}
	err := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		updated, ok, err := finishJob(ctx, tx, job.ID, StatusRunning, status, set)
		if err != nil {
			return err
		}
		if !ok {
			// The sweep already moved the job on: the attempt lost its lease and
			// must not overwrite the newer state.
			s.log.WarnContext(ctx, "job finish ignored because the attempt lost its lease", "job_id", job.ID)
			return nil
		}
		return s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: job.TenantID, ActorID: job.CreatedBy,
			Action: auditAction(status), ResourceType: "job", ResourceID: updated.ID,
			After: auditPayload(updated, set.Error),
		})
	})
	if err != nil {
		s.log.ErrorContext(ctx, "job finish failed", "job_id", job.ID, "error", err)
	}
}

// failWithoutHandler fails a job whose type has no handler in this process,
// which is what a restart without the feature package looks like.
func (s *Service) failWithoutHandler(ctx context.Context, job Job) {
	s.log.ErrorContext(ctx, "job type has no registered handler", "job_id", job.ID, "type", string(job.Type))
	s.finish(ctx, job, StatusFailed, finishSet{
		Progress: 100, Phase: "failed", FinishedAt: s.clock.Now().UTC(),
		Error: &JobError{
			Code:    "job.handler_unavailable",
			Message: "no handler is registered for job type " + string(job.Type),
		},
	})
}

// discardArtifacts removes the outputs of an attempt that must not leave a
// downloadable result behind (failed or cancelled).
func (s *Service) discardArtifacts(ctx context.Context, att *attempt) {
	for _, id := range att.takeArtifacts() {
		if err := s.deleteArtifact(ctx, id); err != nil {
			s.log.WarnContext(ctx, "failed to remove the artifact of an unsuccessful attempt", "artifact_id", id, "error", err)
		}
	}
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
