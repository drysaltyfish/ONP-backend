package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

// The two owner predicates of the job row live here and nowhere else.
//
// ownedRunning is the worker side: every write that belongs to the execution
// (renewal, progress, the terminal state) carries it, so a worker whose lease
// was recovered cannot write into the row a newer attempt owns. The id and the
// worker are $1 and $2 in every statement, so the predicate is spelled once.
//
// recoverableRunning is the sweep side: the row is still running and its lease
// lapsed. The sweep owns nothing; it only acts on a lease that already lapsed,
// so a renewal that raced the sweep wins and nothing is overwritten.
const (
	ownedRunning       = `id=$1 AND worker_id=$2 AND status='running'`
	recoverableRunning = `id=$1 AND status='running' AND lease_until IS NOT NULL AND lease_until <= $2`
)

// ErrLeaseLost reports that the row of an attempt is no longer running under its
// worker: the sweep recovered the job and a newer attempt owns it. Every write
// that carries the owner predicate reports it instead of writing.
var ErrLeaseLost = errors.New("jobs: the attempt no longer owns the job")

// Lease is the ownership handle of one execution. It answers "is this row still
// mine?" and it is the only gate of the writes that belong to the owner: lease
// renewal, progress and the terminal state. A handler never holds a raw SQL
// owner condition, and the outputs of the attempt are reached through it.
type Lease interface {
	// Renew extends the lease by one lease window. It returns ErrLeaseLost when
	// the row is no longer running under this worker, or when the lease already
	// lapsed: a lapsed lease may have been recovered, so it cannot be revived by
	// the worker that let it lapse.
	Renew(ctx context.Context) error
	// Owned reports whether the row is still running under this worker.
	Owned(ctx context.Context) (bool, error)
	// Progress records how far the attempt got.
	Progress(ctx context.Context, percent int, phase string) error
	// Release writes the terminal state of the attempt. It returns ErrLeaseLost
	// and writes nothing when a newer attempt owns the row.
	Release(ctx context.Context, outcome Outcome) error
	// Artifacts is the output store of this attempt. Its tenant comes from the
	// run, so a worker context needs no request identity to remove a row.
	Artifacts() ArtifactStore
}

// Outcome is the terminal fact of one attempt: the status it reached plus the
// columns that status carries. It is the input of Lease.Release and of
// Staging.Release, so both cleanup paths decide on the same fact.
type Outcome struct {
	Status     Status
	Progress   int
	Phase      string
	Error      *JobError
	Result     map[string]any
	FinishedAt time.Time
}

// ArtifactStore removes the outputs an attempt produced. A failed or cancelled
// attempt has no downloadable result, so its artifacts must not outlive it.
type ArtifactStore interface {
	// Discard removes one artifact (row and bytes). A missing row is not an
	// error: the sweep may have purged it first.
	Discard(ctx context.Context, id string) error
	// DiscardAll removes everything this attempt produced, trying every artifact
	// and reporting the first failure.
	DiscardAll(ctx context.Context) error
}

// Staging is the lifecycle of the bytes a job consumes (an uploaded import, for
// example). The framework calls Release once, with the terminal outcome, and
// only while the attempt still owns the row: a lost attempt must not delete an
// input the newer attempt is about to re-run. The slice that stages the input
// decides what each outcome means (a failed attempt keeps it, a succeeded one
// deletes it).
type Staging interface {
	Release(ctx context.Context, outcome Outcome) error
}

// lease is the SQL-backed Lease of one attempt.
type lease struct {
	svc      *Service
	job      Job
	workerID string
	att      *attempt
}

// leaseFor builds the lease of one claimed job. It is the Service field the
// attempt path goes through, so an in-memory test double can drive the same
// execute path without a second process.
func (s *Service) leaseFor(job Job, workerID string, att *attempt) Lease {
	return &lease{svc: s, job: job, workerID: workerID, att: att}
}

// Renew extends the lease while it is still live.
func (l *lease) Renew(ctx context.Context) error {
	now := l.svc.clock.Now().UTC()
	ok, err := extendLease(ctx, l.svc.pool, l.job.ID, l.workerID, now.Add(l.svc.lease), now)
	if err != nil {
		return err
	}
	if !ok {
		return ErrLeaseLost
	}
	return nil
}

// Owned asks the row whether this worker still holds it.
func (l *lease) Owned(ctx context.Context) (bool, error) {
	var owned bool
	if err := l.svc.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM jobs WHERE `+ownedRunning+`)`,
		l.job.ID, l.workerID).Scan(&owned); err != nil {
		return false, err
	}
	return owned, nil
}

// Progress records the progress of the attempt while it owns the row.
func (l *lease) Progress(ctx context.Context, percent int, phase string) error {
	ok, err := setProgress(ctx, l.svc.pool, l.job.ID, l.workerID, percent, phase)
	if err != nil {
		return err
	}
	if !ok {
		return ErrLeaseLost
	}
	return nil
}

// Release writes the terminal state and its audit entry in one transaction. The
// UPDATE carries the owner predicate, so a worker that lost its lease writes
// nothing and hears about it instead.
func (l *lease) Release(ctx context.Context, outcome Outcome) error {
	return db.InTx(ctx, l.svc.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		updated, ok, err := finishJob(ctx, tx, l.job.ID, l.workerID, outcome)
		if err != nil {
			return err
		}
		if !ok {
			return ErrLeaseLost
		}
		return l.svc.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: l.job.TenantID, ActorID: l.job.CreatedBy,
			Action: auditAction(outcome.Status), ResourceType: "job", ResourceID: updated.ID,
			After: auditPayload(updated, outcome.Error),
		})
	})
}

// Artifacts is the artifact store of this attempt.
func (l *lease) Artifacts() ArtifactStore {
	return attemptArtifacts{svc: l.svc, tenantID: l.job.TenantID, att: l.att}
}

// attemptArtifacts removes the outputs of the attempt that produced them. The
// tenant is the run tenant, never the context: a worker context carries no
// request identity, and asking for tenant "" would turn the delete into a
// silent 404 (the P1 this type exists to end).
type attemptArtifacts struct {
	svc      *Service
	tenantID string
	att      *attempt
}

// Discard removes one artifact of this attempt.
func (a attemptArtifacts) Discard(ctx context.Context, id string) error {
	return a.svc.deleteArtifact(ctx, a.tenantID, id)
}

// DiscardAll removes every artifact this attempt produced.
func (a attemptArtifacts) DiscardAll(ctx context.Context) error {
	var first error
	for _, id := range a.att.takeArtifacts() {
		if err := a.Discard(ctx, id); err != nil && first == nil {
			first = err
		}
	}
	return first
}
