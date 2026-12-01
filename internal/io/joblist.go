package io

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/jackc/pgx/v5"
)

// jobColumns is the read projection of one job row. It mirrors the projection
// of internal/platform/jobs, which owns every write and the detail endpoint:
// the import slice only reads jobs back for its list endpoint, and a column
// added to the jobs table must be added here too.
const jobColumns = `j.id, j.tenant_id, j.created_by, j.type, j.status, j.params, j.progress,
	j.phase, j.attempt, j.max_attempts, j.worker_id, j.lease_until, j.error, j.result,
	j.created_at, j.started_at, j.finished_at, j.expires_at`

// artifactContentPath is the public path of the artifact content endpoint. It
// mirrors the path the job framework derives; the import list reports it so a
// dry-run report is downloadable from the list as well as from the job.
func artifactContentPath(artifactID string) string {
	return "/v1/artifacts/" + artifactID + "/content"
}

// listJobs returns one page of a tenant's jobs of one type for one table,
// newest first, together with the total count. The table filter reads the
// table_id the job parameters carry, so a table only ever lists its own
// imports.
func (s *Service) listJobs(ctx context.Context, tenantID string, kind jobs.Kind, tableID string, limit, offset int) ([]jobs.Job, int, error) {
	var total int
	if err := s.pool.QueryRow(ctx,
		"SELECT count(*) FROM jobs WHERE tenant_id=$1 AND type=$2 AND params->>'table_id'=$3",
		tenantID, string(kind), tableID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx,
		"SELECT "+jobColumns+", a.id FROM jobs j "+
			"LEFT JOIN LATERAL (SELECT id FROM job_artifacts WHERE job_id=j.id AND deleted_at IS NULL "+
			"ORDER BY created_at, id LIMIT 1) a ON true "+
			"WHERE j.tenant_id=$1 AND j.type=$2 AND j.params->>'table_id'=$3 "+
			"ORDER BY j.created_at DESC, j.id DESC LIMIT $4 OFFSET $5",
		tenantID, string(kind), tableID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items, err := db.Collect(rows, scanListedJob)
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = []jobs.Job{}
	}
	return items, total, nil
}

// scanListedJob decodes one row of the list projection: a job plus the id of
// its first live artifact.
func scanListedJob(rows pgx.Rows) (jobs.Job, error) {
	var job jobs.Job
	var params, jobErr, result []byte
	var jobType, status string
	var createdBy, workerID, artifactID *string
	err := rows.Scan(
		&job.ID, &job.TenantID, &createdBy, &jobType, &status, &params, &job.Progress,
		&job.Phase, &job.Attempt, &job.MaxAttempts, &workerID, &job.LeaseUntil, &jobErr, &result,
		&job.CreatedAt, &job.StartedAt, &job.FinishedAt, &job.ExpiresAt, &artifactID,
	)
	if err != nil {
		return jobs.Job{}, err
	}
	if createdBy != nil {
		job.CreatedBy = *createdBy
	}
	if workerID != nil {
		job.WorkerID = *workerID
	}
	job.Type = jobs.Kind(jobType)
	job.Status = jobs.Status(status)
	if len(params) > 0 {
		if err := json.Unmarshal(params, &job.Params); err != nil {
			return jobs.Job{}, err
		}
	}
	if len(jobErr) > 0 && string(jobErr) != "null" {
		var failure jobs.JobError
		if err := json.Unmarshal(jobErr, &failure); err != nil {
			return jobs.Job{}, err
		}
		job.Error = &failure
	}
	if len(result) > 0 && string(result) != "null" {
		if err := json.Unmarshal(result, &job.Result); err != nil {
			return jobs.Job{}, err
		}
	}
	if artifactID != nil && *artifactID != "" {
		job.DownloadURL = artifactContentPath(*artifactID)
	}
	return job, nil
}

// tableIDOf reports the table a job parameters object names.
func tableIDOf(params map[string]any) string {
	tableID, _ := params["table_id"].(string)
	return strings.TrimSpace(tableID)
}
