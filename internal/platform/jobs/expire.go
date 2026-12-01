package jobs

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

// ExpireResult counts one maintenance pass. It is returned instead of being
// only logged so a test (and an operator driving the sweep by hand) can assert
// what the pass did.
type ExpireResult struct {
	// Recovered jobs were requeued after their worker stopped renewing.
	Recovered int
	// Failed jobs exhausted their attempts when their lease expired.
	Failed int
	// ExpiredJobs were still pending past their record deadline.
	ExpiredJobs int
	// ExpiredArtifacts lost their download window (410 from now on).
	ExpiredArtifacts int
	// DeletedJobs were purged with the job record retention.
	DeletedJobs int
}

// Expire runs one maintenance pass: it recovers expired leases, expires the
// artifacts past their download window, expires abandoned pending jobs and
// purges job records past their retention. Every step is bounded by sweepBatch
// and idempotent, so running it twice (or from two processes) is safe.
func (s *Service) Expire(ctx context.Context) (ExpireResult, error) {
	now := s.clock.Now().UTC()
	var result ExpireResult
	if err := s.recoverLeases(ctx, now, &result); err != nil {
		return result, err
	}
	if err := s.expirePendingJobs(ctx, now, &result); err != nil {
		return result, err
	}
	if err := s.expireArtifacts(ctx, now, &result); err != nil {
		return result, err
	}
	if err := s.purgeJobs(ctx, now, &result); err != nil {
		return result, err
	}
	return result, nil
}

// recoverLeases requeues (or fails) the running jobs whose lease expired. A job
// with attempts left goes back to pending so another worker runs it; a job at
// its attempt limit is failed, because it will never be claimed again. Both
// writes carry the sweep predicate, so a lease renewed in the meantime wins.
func (s *Service) recoverLeases(ctx context.Context, now time.Time, result *ExpireResult) error {
	jobs, err := listExpiredLeases(ctx, s.pool, now, sweepBatch)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.Attempt < job.MaxAttempts {
			requeued, ok, err := requeueJob(ctx, s.pool, job.ID, now)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			result.Recovered++
			s.log.WarnContext(ctx, "job recovered after its lease expired",
				"job_id", requeued.ID, "attempt", requeued.Attempt, "max_attempts", requeued.MaxAttempts)
			continue
		}
		outcome := Outcome{
			Status: StatusFailed, Progress: 100, Phase: "failed", FinishedAt: now,
			Error: &JobError{
				Code:    "job.lease_expired",
				Message: "the worker stopped renewing the job lease",
			},
		}
		finished, err := s.finishExpired(ctx, job, now, outcome)
		if err != nil {
			return err
		}
		if finished {
			result.Failed++
			s.log.ErrorContext(ctx, "job failed after its lease expired",
				"job_id", job.ID, "attempt", job.Attempt)
		}
	}
	return nil
}

// expirePendingJobs moves the pending jobs past their record deadline to
// expired: nothing claimed them in 30 days, so they will never run.
func (s *Service) expirePendingJobs(ctx context.Context, now time.Time, result *ExpireResult) error {
	jobs, err := listExpiredPending(ctx, s.pool, now, sweepBatch)
	if err != nil {
		return err
	}
	for _, job := range jobs {
		expired := false
		err := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
			updated, ok, err := expirePending(ctx, tx, job.ID, now)
			if err != nil || !ok {
				return err
			}
			expired = true
			return s.auditor.Record(ctx, tx, ports.AuditEvent{
				TenantID: job.TenantID, ActorID: job.CreatedBy,
				Action: auditAction(updated.Status), ResourceType: "job", ResourceID: updated.ID,
				After: auditPayload(updated, updated.Error),
			})
		})
		if err != nil {
			return err
		}
		if expired {
			result.ExpiredJobs++
		}
	}
	return nil
}

// isExportArtifact reports whether an artifact is the output of an export: the
// data export of ticket 15 or the asynchronous audit export of F-PLT-005. A
// dry-run report belongs to an import, so it has no export event.
func isExportArtifact(kind ArtifactKind) bool {
	return kind == ArtifactExport || kind == ArtifactAuditExport
}

// expireArtifacts closes the download window of the artifacts past their
// retention. The row is kept (with its deletion stamp) so the endpoint can
// answer 410 instead of 404; the bytes are removed. Removing the bytes and
// stamping the row are one step: a removal that fails rolls the stamp back, so
// the next sweep retries instead of leaving an orphan file nothing ever sees
// again. The row stays 410 in the meantime because expires_at is already past.
func (s *Service) expireArtifacts(ctx context.Context, now time.Time, result *ExpireResult) error {
	artifacts, err := listExpiredArtifacts(ctx, s.pool, now, sweepBatch)
	if err != nil {
		return err
	}
	for _, artifact := range artifacts {
		expired := false
		err := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
			if err := removeFile(artifact.storagePath); err != nil {
				return err
			}
			if _, ok, err := markArtifactDeleted(ctx, tx, artifact.ID, now); err != nil || !ok {
				return err
			}
			expired = true
			if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
				TenantID: artifact.TenantID,
				Action:   "artifact.expire", ResourceType: "artifact", ResourceID: artifact.ID,
				After: map[string]any{"job_id": artifact.JobID, "byte_size": artifact.ByteSize},
			}); err != nil {
				return err
			}
			// An export artifact closing its download window is also the export
			// event of spec D3.7: the task row stays readable, the bytes do not.
			if !isExportArtifact(artifact.Kind) {
				return nil
			}
			return s.auditor.Record(ctx, tx, ports.AuditEvent{
				TenantID: artifact.TenantID,
				Action:   "export.expire", ResourceType: "export", ResourceID: artifact.JobID,
				After: map[string]any{
					"job_id": artifact.JobID, "artifact_id": artifact.ID, "byte_size": artifact.ByteSize,
				},
			})
		})
		if err != nil {
			// One artifact that cannot be removed must not stop the rest of the
			// sweep; the row is untouched, so the next pass tries again.
			s.log.ErrorContext(ctx, "failed to remove an expired artifact file; the next sweep retries",
				"artifact_id", artifact.ID, "error", err)
			continue
		}
		if expired {
			result.ExpiredArtifacts++
		}
	}
	return nil
}

// finishExpired applies the terminal state of an attempt the sweep recovered,
// with its audit entry. The write carries the sweep predicate, so a lease
// renewed after the sweep read it is left running.
func (s *Service) finishExpired(ctx context.Context, job Job, now time.Time, outcome Outcome) (bool, error) {
	finished := false
	err := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		updated, ok, err := finishExpiredJob(ctx, tx, job.ID, now, outcome)
		if err != nil || !ok {
			return err
		}
		finished = true
		return s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: job.TenantID, ActorID: job.CreatedBy,
			Action: auditAction(outcome.Status), ResourceType: "job", ResourceID: updated.ID,
			After: auditPayload(updated, outcome.Error),
		})
	})
	return finished, err
}

// purgeJobs deletes the job records past their retention, with the artifact
// files that somehow survived their own (shorter) window.
func (s *Service) purgeJobs(ctx context.Context, now time.Time, result *ExpireResult) error {
	before := now.Add(-JobRetention)
	ids, err := listPurgeableJobs(ctx, s.pool, before, sweepBatch)
	if err != nil {
		return err
	}
	for _, id := range ids {
		paths, err := listJobArtifactPaths(ctx, s.pool, id)
		if err != nil {
			return err
		}
		if err := deleteJob(ctx, s.pool, id); err != nil {
			return err
		}
		for _, path := range paths {
			if err := removeFile(path); err != nil {
				s.log.ErrorContext(ctx, "failed to remove the artifact of a purged job",
					"job_id", id, "error", err)
			}
		}
		result.DeletedJobs++
	}
	return nil
}

// maintenanceLoop runs the sweep on a timer until the service stops.
func (s *Service) maintenanceLoop(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.maintenance)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.Expire(ctx); err != nil && ctx.Err() == nil {
				s.log.WarnContext(ctx, "job maintenance sweep failed", "error", err)
			}
		}
	}
}
