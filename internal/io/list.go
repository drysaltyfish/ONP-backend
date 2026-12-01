package io

import (
	"context"
	"encoding/json"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/jackc/pgx/v5"
)

// exportColumns is the task projection of the list endpoint. It is deliberately
// narrower than the job row: the list is about an export, not about the lease
// and worker columns an operator reads through /v1/jobs.
const exportColumns = `id, status, progress, phase, error, result, params,
	created_at, finished_at, expires_at`

// artifactContentPath is the public download path of one artifact. It mirrors
// the task framework's own derivation: the artifact is addressed by id only and
// the content endpoint is the single download surface of the product.
const artifactContentPath = "/v1/artifacts/"

// listExports pages the export tasks of one table, newest first. The jobs table
// is the only source: the submit path does not keep a second copy of the task.
func (s *Service) listExports(ctx context.Context, tenantID, tableID string, limit, offset int) ([]Export, int, error) {
	var total int
	countErr := s.pool.QueryRow(ctx, `SELECT count(*) FROM jobs
		WHERE tenant_id=$1 AND type=$2 AND params->>'table_id'=$3`,
		tenantID, string(jobs.KindExport), tableID).Scan(&total)
	if _, err := db.One("export", total, countErr); err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+exportColumns+` FROM jobs
		WHERE tenant_id=$1 AND type=$2 AND params->>'table_id'=$3
		ORDER BY created_at DESC, id DESC LIMIT $4 OFFSET $5`,
		tenantID, string(jobs.KindExport), tableID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items, err := db.Collect(rows, scanExport)
	if _, err := db.One("export", items, err); err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = []Export{}
	}
	urls, err := s.artifactURLs(ctx, exportIDs(items))
	if err != nil {
		return nil, 0, err
	}
	for index := range items {
		items[index].DownloadURL = urls[items[index].ID]
	}
	return items, total, nil
}

// scanExport decodes one task row into the export view.
func scanExport(rows pgx.Rows) (Export, error) {
	var out Export
	var status string
	var jobErr, result, params []byte
	if err := rows.Scan(&out.ID, &status, &out.Progress, &out.Phase, &jobErr, &result,
		&params, &out.CreatedAt, &out.FinishedAt, &out.ExpiresAt); err != nil {
		return Export{}, err
	}
	out.Status = jobs.Status(status)
	if len(params) > 0 {
		var decoded map[string]any
		if err := json.Unmarshal(params, &decoded); err != nil {
			return Export{}, err
		}
		out.Format = stringParam(decoded, paramFormat)
	}
	if len(jobErr) > 0 && string(jobErr) != "null" {
		var failure jobs.JobError
		if err := json.Unmarshal(jobErr, &failure); err != nil {
			return Export{}, err
		}
		out.Error = &failure
	}
	if len(result) > 0 && string(result) != "null" {
		var decoded map[string]any
		if err := json.Unmarshal(result, &decoded); err != nil {
			return Export{}, err
		}
		out.Rows = int64Of(decoded["rows"])
	}
	return out, nil
}

// artifactURLs returns the downloadable artifact of each job in the page. A job
// that produced none (still running, failed, or past the download window) has
// no entry.
func (s *Service) artifactURLs(ctx context.Context, jobIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(jobIDs))
	if len(jobIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT ON (job_id) job_id, id FROM job_artifacts
		WHERE job_id = ANY($1) AND deleted_at IS NULL
		ORDER BY job_id, created_at, id`, jobIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found, err := db.Collect(rows, func(rows pgx.Rows) (artifactRef, error) {
		var ref artifactRef
		err := rows.Scan(&ref.jobID, &ref.artifactID)
		return ref, err
	})
	if _, err := db.One("artifact", found, err); err != nil {
		return nil, err
	}
	for _, ref := range found {
		out[ref.jobID] = artifactContentPath + ref.artifactID + "/content"
	}
	return out, nil
}

// artifactRef is one job to artifact association.
type artifactRef struct {
	jobID      string
	artifactID string
}

// exportIDs lists the task ids of one page.
func exportIDs(items []Export) []string {
	out := make([]string, len(items))
	for index, item := range items {
		out[index] = item.ID
	}
	return out
}
