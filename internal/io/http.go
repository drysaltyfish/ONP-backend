package io

import (
	"context"
	"net/http"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

// handleSubmit accepts one upload and queues the import job. Every rejection a
// caller can provoke (format, mapping, size, row count) is answered here with
// its own status code; only a valid file becomes a job.
func (s *Service) handleImportSubmit(w http.ResponseWriter, r *http.Request) {
	job, err := s.Submit(r.Context(), httpx.PathParam(r, "table_id"), r)
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.JSON(w, http.StatusAccepted, job)
}

func (s *Service) handleImportList(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	page, err := s.ListImports(r.Context(), r)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: page}, nil
}

func (s *Service) handleImportGet(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	job, err := s.GetImport(r.Context(), httpx.PathParam(r, "import_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: job}, nil
}

// ListImports returns one offset page of the imports of a table the caller may
// read. The read scope authorizes record:read and supplies the tenant, so a
// table of another tenant is a 404 before any job is read.
func (s *Service) ListImports(ctx context.Context, r *http.Request) (pagination.Page[jobs.Job], error) {
	tableID := httpx.PathParam(r, "table_id")
	scope, err := s.records.ReadScope(ctx, tableID)
	if err != nil {
		return pagination.Page[jobs.Job]{}, err
	}
	tenantID := scope.Sub.TenantID
	page, err := pagination.Offset(r, s.limits, tenantID)
	if err != nil {
		return pagination.Page[jobs.Job]{}, err
	}
	if s.jobs == nil {
		return pagination.Page[jobs.Job]{}, errInternal("the job framework is not configured")
	}
	items, total, err := s.jobs.List(ctx, jobs.Filter{
		TenantID: tenantID, Kind: jobs.KindImport, TableID: tableID,
		Limit: page.Limit, Offset: page.Offset,
	})
	if err != nil {
		return pagination.Page[jobs.Job]{}, err
	}
	return pagination.NewOffsetPage(items, total), nil
}

// taskTableID is the table one task's parameters name. A task without one
// cannot be addressed through a table-scoped detail endpoint.
func taskTableID(job jobs.Job) string {
	return strings.TrimSpace(stringParam(job.Params, paramTableID))
}

// requireTableReadable re-checks the read scope of the table a task belongs to.
// Authorization was decided when the task was submitted; a detail read happens
// later, so the grant may be gone by then. Both detail endpoints call this, so
// their authorization models cannot drift apart again (ticket 20,
// docs/imports-exports.md §14).
func (s *Service) requireTableReadable(ctx context.Context, tableID string) error {
	_, err := s.records.ReadScope(ctx, tableID)
	return err
}

// GetImport returns one import job of the caller. A job of another type and a
// job whose table the caller may no longer read are both a 404: the detail
// endpoint must not reveal more than the list.
func (s *Service) GetImport(ctx context.Context, id string) (jobs.Job, error) {
	job, err := s.jobs.Get(ctx, id)
	if err != nil {
		return jobs.Job{}, err
	}
	if job.Type != jobs.KindImport {
		return jobs.Job{}, errImportNotFound()
	}
	tableID := taskTableID(job)
	if tableID == "" {
		return jobs.Job{}, errImportNotFound()
	}
	if err := s.requireTableReadable(ctx, tableID); err != nil {
		return jobs.Job{}, errImportNotFound()
	}
	return job, nil
}
