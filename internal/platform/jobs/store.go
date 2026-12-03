package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// jobColumns is the projection every job query returns, in scanJob order.
const jobColumns = `id, tenant_id, created_by, type, status, params, progress, phase,
	attempt, max_attempts, worker_id, lease_until, error, result,
	created_at, started_at, finished_at, expires_at`

// artifactColumns is the projection every artifact query returns.
const artifactColumns = `id, tenant_id, job_id, kind, filename, content_type, byte_size,
	checksum_sha256, storage_path, created_at, expires_at, deleted_at`

// insertJob writes one pending job.
func insertJob(ctx context.Context, tx pgx.Tx, job Job) error {
	_, err := tx.Exec(ctx, `INSERT INTO jobs (`+jobColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
		job.ID, job.TenantID, nullableText(job.CreatedBy), string(job.Type), string(job.Status),
		jsonObject(job.Params), job.Progress, job.Phase, job.Attempt, job.MaxAttempts,
		nullableText(job.WorkerID), job.LeaseUntil, jsonError(job.Error), jsonOptional(job.Result),
		job.CreatedAt, job.StartedAt, job.FinishedAt, job.ExpiresAt,
	)
	return err
}

// getJob reads one job of a tenant. The tenant filter is part of the read, so a
// foreign job is indistinguishable from a missing one.
func getJob(ctx context.Context, q db.Querier, tenantID, id string) (Job, error) {
	row := q.QueryRow(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id=$1 AND tenant_id=$2`, id, tenantID)
	job, err := readJob(row)
	if err != nil {
		return Job{}, translateNotFound(err, errJobNotFound())
	}
	return job, nil
}

// getJobByID reads one job without the tenant filter. Only the worker uses it:
// the row it holds was claimed through the tenant-scoped claim query.
func getJobByID(ctx context.Context, q db.Querier, id string) (Job, error) {
	row := q.QueryRow(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id=$1`, id)
	job, err := readJob(row)
	if err != nil {
		return Job{}, translateNotFound(err, errJobNotFound())
	}
	return job, nil
}

// claimNext locks one pending job and starts it. Candidates are taken with
// SKIP LOCKED so two workers never fight over the same row. The per-tenant
// concurrency cap is enforced with a transaction-scoped advisory lock on the
// tenant: a candidate whose tenant already has a job being claimed by another
// worker is skipped, which keeps the running count stable while it is checked.
func claimNext(ctx context.Context, pool *pgxpool.Pool, workerID string, now time.Time, lease time.Duration, concurrency func(tenantID string) int) (Job, bool, error) {
	var claimed Job
	found := false
	err := db.InTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, tenant_id FROM jobs
			WHERE status='pending'
			ORDER BY created_at, id
			LIMIT 16
			FOR UPDATE SKIP LOCKED`)
		if err != nil {
			return err
		}
		type candidate struct{ id, tenant string }
		candidates, err := db.Collect(rows, func(rows pgx.Rows) (candidate, error) {
			var c candidate
			err := rows.Scan(&c.id, &c.tenant)
			return c, err
		})
		rows.Close()
		if err != nil {
			return err
		}
		for _, c := range candidates {
			locked, err := tryTenantLock(ctx, tx, c.tenant)
			if err != nil {
				return err
			}
			if !locked {
				continue
			}
			running, err := countRunning(ctx, tx, c.tenant)
			if err != nil {
				return err
			}
			if limit := concurrency(c.tenant); limit > 0 && running >= limit {
				continue
			}
			row := tx.QueryRow(ctx, `UPDATE jobs SET status='running', attempt=attempt+1,
				worker_id=$2, lease_until=$3, started_at=COALESCE(started_at,$4),
				progress=0, phase='starting', error=NULL
				WHERE id=$1 AND status='pending'
				RETURNING `+jobColumns, c.id, workerID, now.Add(lease), now)
			claimed, err = scanJob(row)
			if err != nil {
				return err
			}
			found = true
			return nil
		}
		return nil
	})
	if err != nil {
		return Job{}, false, err
	}
	return claimed, found, nil
}

// tryTenantLock takes the transaction-scoped advisory lock of one tenant. The
// key is a hash of the tenant id, so a collision can only skip a claim (never
// admit one): the worst case is a delayed job, not a violated cap.
func tryTenantLock(ctx context.Context, tx pgx.Tx, tenantID string) (bool, error) {
	var locked bool
	err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtext($1)::bigint)`, tenantID).Scan(&locked)
	return locked, err
}

// countRunning counts the jobs a tenant is executing right now.
func countRunning(ctx context.Context, q db.Querier, tenantID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE tenant_id=$1 AND status='running'`, tenantID).Scan(&n)
	return n, err
}

// extendLease renews the lease of a job the worker still owns. It reports
// false when the row is no longer running under that worker, or when the lease
// already lapsed: a lapsed lease may have been recovered by the sweep, so the
// worker that let it lapse must stop and discard its result.
func extendLease(ctx context.Context, q db.Querier, id, workerID string, until, now time.Time) (bool, error) {
	tag, err := q.Exec(ctx, `UPDATE jobs SET lease_until=$3 WHERE `+ownedRunning+` AND lease_until > $4`,
		id, workerID, until, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// setProgress records the progress of a job the worker still owns. It reports
// false once the row stopped being this worker's.
//
// A stored cancel request outranks the progress phase (ADR-0015 decision 6):
// the row keeps phase=cancelling until the handler returned, so a long-running
// attempt that keeps reporting progress still shows "cancelling" to the
// operator instead of covering it with the progress phase. The update still
// writes the progress and the owner predicate still decides whether this
// worker may write at all; a row that matches is this worker's, so a zero row
// count means the lease was lost, never that the phase was left alone.
func setProgress(ctx context.Context, q db.Querier, id, workerID string, percent int, phase string) (bool, error) {
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	tag, err := q.Exec(ctx, `UPDATE jobs SET progress=$3, phase = CASE WHEN phase='cancelling' THEN phase ELSE $4 END WHERE `+ownedRunning,
		id, workerID, percent, phase)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// finishJob moves a running job to a terminal status. The UPDATE carries the
// owner predicate, so a worker whose lease was recovered cannot overwrite the
// state of the newer attempt; the sweep has its own statement below.
func finishJob(ctx context.Context, q db.Querier, id, workerID string, outcome Outcome) (Job, bool, error) {
	row := q.QueryRow(ctx, `UPDATE jobs SET status=$3, progress=$4, phase=$5, error=$6, result=$7,
		finished_at=$8, worker_id=NULL, lease_until=NULL
		WHERE `+ownedRunning+`
		RETURNING `+jobColumns,
		id, workerID, string(outcome.Status), outcome.Progress, outcome.Phase, jsonError(outcome.Error),
		jsonOptional(outcome.Result), outcome.FinishedAt)
	job, err := scanJob(row)
	if err != nil {
		if noMatchingRow(err) {
			return Job{}, false, nil
		}
		return Job{}, false, err
	}
	return job, true, nil
}

// requeueJob returns a running job to pending after its lease expired. The
// attempt counter is not touched: the next claim increments it. The UPDATE
// carries the sweep predicate, so a lease renewed after the sweep read it is
// left alone.
func requeueJob(ctx context.Context, q db.Querier, id string, now time.Time) (Job, bool, error) {
	row := q.QueryRow(ctx, `UPDATE jobs SET status='pending', worker_id=NULL, lease_until=NULL, phase='', progress=0
		WHERE `+recoverableRunning+`
		RETURNING `+jobColumns, id, now)
	job, err := scanJob(row)
	if err != nil {
		if noMatchingRow(err) {
			return Job{}, false, nil
		}
		return Job{}, false, err
	}
	return job, true, nil
}

// finishExpiredJob closes a running job whose lease lapsed: the sweep failed it
// because it has no attempt left. Like requeueJob it carries the sweep
// predicate, so a renewal that raced the sweep wins.
func finishExpiredJob(ctx context.Context, q db.Querier, id string, now time.Time, outcome Outcome) (Job, bool, error) {
	row := q.QueryRow(ctx, `UPDATE jobs SET status=$3, progress=$4, phase=$5, error=$6, result=$7,
		finished_at=$8, worker_id=NULL, lease_until=NULL
		WHERE `+recoverableRunning+`
		RETURNING `+jobColumns,
		id, now, string(outcome.Status), outcome.Progress, outcome.Phase, jsonError(outcome.Error),
		jsonOptional(outcome.Result), outcome.FinishedAt)
	job, err := scanJob(row)
	if err != nil {
		if noMatchingRow(err) {
			return Job{}, false, nil
		}
		return Job{}, false, err
	}
	return job, true, nil
}

// cancelPending moves a not-yet-claimed job straight to cancelled.
func cancelPending(ctx context.Context, q db.Querier, id string, now time.Time) (Job, bool, error) {
	row := q.QueryRow(ctx, `UPDATE jobs SET status='cancelled', phase='cancelled', finished_at=$2, worker_id=NULL, lease_until=NULL
		WHERE id=$1 AND status='pending'
		RETURNING `+jobColumns, id, now)
	job, err := scanJob(row)
	if err != nil {
		if noMatchingRow(err) {
			return Job{}, false, nil
		}
		return Job{}, false, err
	}
	return job, true, nil
}

// expirePending moves an abandoned pending job to expired and records why.
func expirePending(ctx context.Context, q db.Querier, id string, now time.Time) (Job, bool, error) {
	row := q.QueryRow(ctx, `UPDATE jobs SET status='expired', phase='expired', error=$3,
		finished_at=$2, worker_id=NULL, lease_until=NULL
		WHERE id=$1 AND status='pending'
		RETURNING `+jobColumns, id, now, jsonError(&JobError{
		Code: "job.expired", Message: "the job expired before it ran",
	}))
	job, err := scanJob(row)
	if err != nil {
		if noMatchingRow(err) {
			return Job{}, false, nil
		}
		return Job{}, false, err
	}
	return job, true, nil
}

// listExpiredLeases returns the running jobs whose worker stopped renewing.
func listExpiredLeases(ctx context.Context, q db.Querier, now time.Time, limit int) ([]Job, error) {
	rows, err := q.Query(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE status='running' AND lease_until IS NOT NULL AND lease_until <= $1
		ORDER BY lease_until LIMIT $2`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return db.Collect(rows, scanJobRows)
}

// listExpiredPending returns the pending jobs past their retention deadline.
func listExpiredPending(ctx context.Context, q db.Querier, now time.Time, limit int) ([]Job, error) {
	rows, err := q.Query(ctx, `SELECT `+jobColumns+` FROM jobs
		WHERE status='pending' AND expires_at <= $1
		ORDER BY expires_at LIMIT $2`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return db.Collect(rows, scanJobRows)
}

// listPurgeableJobs returns the terminal jobs past the record retention window.
func listPurgeableJobs(ctx context.Context, q db.Querier, before time.Time, limit int) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT id FROM jobs
		WHERE status IN ('succeeded','failed','cancelled','expired')
		  AND COALESCE(finished_at, created_at) <= $1
		ORDER BY COALESCE(finished_at, created_at) LIMIT $2`, before, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return db.Collect(rows, func(rows pgx.Rows) (string, error) {
		var id string
		err := rows.Scan(&id)
		return id, err
	})
}

// markCancelling publishes the cancel request of a running job this worker owns.
// It is not a terminal state: the status stays running until the handler returned
// and rolled its own work back. The owner predicate keeps the phase off a row a
// newer attempt already owns.
func markCancelling(ctx context.Context, q db.Querier, id, workerID string) (bool, error) {
	tag, err := q.Exec(ctx, `UPDATE jobs SET phase='cancelling' WHERE `+ownedRunning, id, workerID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// deleteJob removes one terminal job; its artifacts cascade.
func deleteJob(ctx context.Context, q db.Querier, id string) error {
	_, err := q.Exec(ctx, `DELETE FROM jobs WHERE id=$1`, id)
	return err
}

// insertArtifact records one stored artifact.
func insertArtifact(ctx context.Context, q db.Querier, a Artifact) error {
	_, err := q.Exec(ctx, `INSERT INTO job_artifacts (`+artifactColumns+`)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		a.ID, a.TenantID, a.JobID, string(a.Kind), a.Filename, a.ContentType,
		a.ByteSize, a.ChecksumSHA256, a.storagePath, a.CreatedAt, a.ExpiresAt, a.deletedAt,
	)
	return err
}

// getArtifact reads one artifact of a tenant.
func getArtifact(ctx context.Context, q db.Querier, tenantID, id string) (Artifact, error) {
	row := q.QueryRow(ctx, `SELECT `+artifactColumns+` FROM job_artifacts WHERE id=$1 AND tenant_id=$2`, id, tenantID)
	artifact, err := readArtifact(row)
	if err != nil {
		return Artifact{}, translateNotFound(err, errArtifactNotFound())
	}
	return artifact, nil
}

// defaultListLimit bounds a List call that names no limit.
const defaultListLimit = 100

// listJobs returns one page of jobs matching filter, newest first, with the
// total count of the filter. The tenant filter is part of the read, so a list
// can never leak another tenant's tasks.
func listJobs(ctx context.Context, q db.Querier, filter Filter) ([]Job, int, error) {
	where := []string{"tenant_id = $1"}
	args := []any{filter.TenantID}
	if filter.Kind != "" {
		args = append(args, string(filter.Kind))
		where = append(where, fmt.Sprintf("type = $%d", len(args)))
	}
	if filter.TableID != "" {
		args = append(args, filter.TableID)
		where = append(where, fmt.Sprintf("params->>'table_id' = $%d", len(args)))
	}
	clause := strings.Join(where, " AND ")
	var total int
	countErr := q.QueryRow(ctx, "SELECT count(*) FROM jobs WHERE "+clause, args...).Scan(&total)
	if err := db.Classify(countErr); err != nil {
		return nil, 0, err
	}
	pageArgs := append(append([]any(nil), args...), filter.Limit, filter.Offset)
	rows, err := q.Query(ctx, "SELECT "+jobColumns+" FROM jobs WHERE "+clause+
		fmt.Sprintf(" ORDER BY created_at DESC, id DESC LIMIT $%d OFFSET $%d", len(args)+1, len(args)+2),
		pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items, err := db.Collect(rows, scanJobRows)
	if err := db.Classify(err); err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = []Job{}
	}
	return items, total, nil
}

// jobIDs lists the ids of one page, in page order.
func jobIDs(items []Job) []string {
	out := make([]string, len(items))
	for index, item := range items {
		out[index] = item.ID
	}
	return out
}

// artifactURLs returns the download path of the first live artifact of every
// job of one page. A job that produced none (still running, failed, or past the
// download window) has no entry.
func artifactURLs(ctx context.Context, q db.Querier, ids []string) (map[string]string, error) {
	out := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (job_id) job_id, id FROM job_artifacts
		WHERE job_id = ANY($1) AND deleted_at IS NULL
		ORDER BY job_id, created_at, id`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found, err := db.Collect(rows, func(rows pgx.Rows) (artifactRef, error) {
		var ref artifactRef
		err := rows.Scan(&ref.jobID, &ref.artifactID)
		return ref, err
	})
	if err := db.Classify(err); err != nil {
		return nil, err
	}
	for _, ref := range found {
		out[ref.jobID] = artifactContentPath(ref.artifactID)
	}
	return out, nil
}

// artifactRef is one job to artifact association.
type artifactRef struct {
	jobID      string
	artifactID string
}

// firstArtifact returns the first live artifact of one job, or false when the
// job produced none.
func firstArtifact(ctx context.Context, q db.Querier, jobID string) (Artifact, bool, error) {
	row := q.QueryRow(ctx, `SELECT `+artifactColumns+` FROM job_artifacts
		WHERE job_id=$1 AND deleted_at IS NULL ORDER BY created_at, id LIMIT 1`, jobID)
	artifact, err := scanArtifact(row)
	if err != nil {
		if noMatchingRow(err) {
			return Artifact{}, false, nil
		}
		return Artifact{}, false, err
	}
	return artifact, true, nil
}

// listExpiredArtifacts returns the live artifacts past their retention window.
func listExpiredArtifacts(ctx context.Context, q db.Querier, now time.Time, limit int) ([]Artifact, error) {
	rows, err := q.Query(ctx, `SELECT `+artifactColumns+` FROM job_artifacts
		WHERE deleted_at IS NULL AND expires_at <= $1
		ORDER BY expires_at LIMIT $2`, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return db.Collect(rows, scanArtifactRows)
}

// listJobArtifactPaths returns the storage paths of every artifact of a job,
// including the expired ones, so a purge can remove the files too.
func listJobArtifactPaths(ctx context.Context, q db.Querier, jobID string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT storage_path FROM job_artifacts WHERE job_id=$1`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return db.Collect(rows, func(rows pgx.Rows) (string, error) {
		var path string
		err := rows.Scan(&path)
		return path, err
	})
}

// markArtifactDeleted stamps one artifact as expired and returns its row.
func markArtifactDeleted(ctx context.Context, q db.Querier, id string, now time.Time) (Artifact, bool, error) {
	row := q.QueryRow(ctx, `UPDATE job_artifacts SET deleted_at=$2 WHERE id=$1 AND deleted_at IS NULL
		RETURNING `+artifactColumns, id, now)
	artifact, err := scanArtifact(row)
	if err != nil {
		if noMatchingRow(err) {
			return Artifact{}, false, nil
		}
		return Artifact{}, false, err
	}
	return artifact, true, nil
}

// readJob scans one job row through the single database classifier.
func readJob(row pgx.Row) (Job, error) {
	job, err := scanJob(row)
	return db.One("job", job, err)
}

// readArtifact scans one artifact row through the single database classifier.
func readArtifact(row pgx.Row) (Artifact, error) {
	artifact, err := scanArtifact(row)
	return db.One("artifact", artifact, err)
}

func scanJob(row pgx.Row) (Job, error) {
	var job Job
	var params, jobErr, result []byte
	var jobType, status string
	// created_by and worker_id are nullable columns: a job submitted by a
	// system path has no creator, and a job that no worker holds has no owner.
	var createdBy, workerID *string
	err := row.Scan(
		&job.ID, &job.TenantID, &createdBy, &jobType, &status, &params, &job.Progress, &job.Phase,
		&job.Attempt, &job.MaxAttempts, &workerID, &job.LeaseUntil, &jobErr, &result,
		&job.CreatedAt, &job.StartedAt, &job.FinishedAt, &job.ExpiresAt,
	)
	if err != nil {
		return Job{}, err
	}
	if createdBy != nil {
		job.CreatedBy = *createdBy
	}
	if workerID != nil {
		job.WorkerID = *workerID
	}
	job.Type = Kind(jobType)
	job.Status = Status(status)
	if len(params) > 0 {
		if err := json.Unmarshal(params, &job.Params); err != nil {
			return Job{}, err
		}
	}
	if len(jobErr) > 0 && string(jobErr) != "null" {
		var je JobError
		if err := json.Unmarshal(jobErr, &je); err != nil {
			return Job{}, err
		}
		job.Error = &je
	}
	if len(result) > 0 && string(result) != "null" {
		if err := json.Unmarshal(result, &job.Result); err != nil {
			return Job{}, err
		}
	}
	return job, nil
}

func scanJobRows(rows pgx.Rows) (Job, error) { return scanJob(rows) }

func scanArtifact(row pgx.Row) (Artifact, error) {
	var a Artifact
	var kind string
	err := row.Scan(
		&a.ID, &a.TenantID, &a.JobID, &kind, &a.Filename, &a.ContentType, &a.ByteSize,
		&a.ChecksumSHA256, &a.storagePath, &a.CreatedAt, &a.ExpiresAt, &a.deletedAt,
	)
	if err != nil {
		return Artifact{}, err
	}
	a.Kind = ArtifactKind(kind)
	return a, nil
}

func scanArtifactRows(rows pgx.Rows) (Artifact, error) { return scanArtifact(rows) }

// noMatchingRow reports a missing row from a RETURNING clause: those statements
// bypass db.One on purpose, because "nothing matched" is a state-machine
// answer (the writer no longer owns the row), not a 404.
func noMatchingRow(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// errStateChanged reports that a job row moved between the decision a write was
// based on and the write itself. It never reaches a caller: the cancel path
// re-reads the row and decides again on the state that is there now.
var errStateChanged = errors.New("jobs: the job state changed")

// jsonObject encodes a JSON object column. A nil map becomes an empty object:
// params and the other object columns are NOT NULL, and an absent input is "no
// parameters", not "unknown".
func jsonObject(value map[string]any) any {
	if value == nil {
		return []byte("{}")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return []byte("{}")
	}
	return raw
}

// jsonOptional encodes a nullable JSON object column.
func jsonOptional(value map[string]any) any {
	if value == nil {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return raw
}

// jsonError encodes an optional job error for a jsonb column.
func jsonError(value *JobError) any {
	if value == nil {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return raw
}

// nullableText stores an empty string as NULL.
func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}
