package io

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/views"
)

// handleSubmit accepts one export request. The request is resolved and probed
// through the read pipeline before the job is submitted, so a refused request
// never leaves a task behind and never reaches a worker.
func (s *Service) handleSubmit(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if s.jobs == nil {
		return httpx.Result{}, errInternal("the job framework is not configured")
	}
	plan := exportPlan{TableID: httpx.PathParam(r, "table_id")}
	var in ExportInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	plan.Format, plan.ViewID, plan.Filter, plan.Fields = in.Format, in.ViewID, in.Filter, in.Fields
	if err := plan.normalize(); err != nil {
		return httpx.Result{}, err
	}
	source, err := s.resolve(r.Context(), plan)
	if err != nil {
		return httpx.Result{}, err
	}
	// One row is enough to prove the filter compiles, the view is readable and
	// the table is in scope; the export itself is the worker's work.
	zero := 0
	if _, err := source.pager.page(r.Context(), &zero, "", 1); err != nil {
		return httpx.Result{}, err
	}
	job, err := s.jobs.Submit(r.Context(), jobs.SubmitInput{Type: jobs.KindExport, Params: plan.params()})
	if err != nil {
		return httpx.Result{}, err
	}
	// The request is authorized and the job exists: the submit entry is the audit
	// fact of what was asked, the succeed/fail entries below of what it produced
	// (spec D3.7).
	s.recordAudit(r.Context(), ports.AuditEvent{
		Action: "export.submit", ResourceType: "export", ResourceID: job.ID,
		After: map[string]any{
			"table_id": plan.TableID, "format": plan.Format, "view_id": plan.ViewID,
			"fields": len(plan.Fields), "filter": plan.Filter,
		},
	})
	return httpx.Result{Status: http.StatusAccepted, Body: job}, nil
}

// handleGet reports one export task. The id is a job id, but only an export job
// is addressable here: /v1/exports is not a second /v1/jobs.
func (s *Service) handleGet(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if s.jobs == nil {
		return httpx.Result{}, errInternal("the job framework is not configured")
	}
	job, err := s.jobs.Get(r.Context(), httpx.PathParam(r, "export_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	if job.Type != jobs.KindExport {
		return httpx.Result{}, errExportNotFound()
	}
	tableID := taskTableID(job)
	if tableID == "" {
		return httpx.Result{}, errExportNotFound()
	}
	// The same re-check as /v1/imports/{import_id}: the task of a table the
	// caller may no longer read is a 404, not a 403, so the detail cannot
	// confirm that the task exists (docs/imports-exports.md §14).
	if err := s.requireTableReadable(r.Context(), tableID); err != nil {
		return httpx.Result{}, errExportNotFound()
	}
	return httpx.Result{Status: http.StatusOK, Body: exportOf(job)}, nil
}

// errExportNotFound is the canonical 404 of the export detail endpoint: an
// unknown job, a job of another kind and a job whose table the caller may no
// longer read are indistinguishable from outside, exactly like the import
// detail (docs/imports-exports.md §14; the OpenAPI table documents
// job.not_found for both).
func errExportNotFound() *errs.Error {
	return errs.New("job.not_found", http.StatusNotFound, "export not found")
}

// handleList pages the export tasks of one table, newest first.
func (s *Service) handleList(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if s.jobs == nil {
		return httpx.Result{}, errInternal("the job framework is not configured")
	}
	tableID := httpx.PathParam(r, "table_id")
	// Resolving the read scope is what makes the list of another tenant's table
	// a 404 instead of a leak of its task history; the scope also supplies the
	// tenant the jobs belong to. The caller's active tenant is not it: a
	// platform administrator has none, so its own tenant would list nothing.
	scope, err := s.records.ReadScope(r.Context(), tableID)
	if err != nil {
		return httpx.Result{}, err
	}
	page, err := pagination.Offset(r, s.limits, scope.Sub.TenantID)
	if err != nil {
		return httpx.Result{}, err
	}
	jobsPage, total, err := s.jobs.List(r.Context(), jobs.Filter{
		TenantID: scope.Sub.TenantID, Kind: jobs.KindExport, TableID: tableID,
		Limit: page.Limit, Offset: page.Offset,
	})
	if err != nil {
		return httpx.Result{}, err
	}
	items := make([]Export, len(jobsPage))
	for index, job := range jobsPage {
		items[index] = exportOf(job)
	}
	return httpx.Result{Status: http.StatusOK, Body: offsetPage(items, total)}, nil
}

// resolve turns the validated plan into the source of rows and the columns the
// file declares.
func (s *Service) resolve(ctx context.Context, plan exportPlan) (resolved, error) {
	scope, err := s.records.ReadScope(ctx, plan.TableID)
	if err != nil {
		return resolved{}, err
	}
	var mask map[string]struct{}
	if plan.ViewID != "" {
		view, err := s.views.Get(ctx, plan.ViewID)
		if err != nil {
			return resolved{}, err
		}
		if view.TableID != plan.TableID {
			return resolved{}, errs.NotFound("view")
		}
		// The columns of a view export are the visible field set of the view
		// read: the export projection takes its mask from views.EffectiveRead
		// instead of re-deriving it (spec D8.1, one field-trimming exit).
		readPlan := views.EffectiveRead(scope.Fields, view.Type, view.Config, s.registry)
		mask = make(map[string]struct{}, len(readPlan.Mask))
		for _, fieldID := range readPlan.Mask {
			mask[fieldID] = struct{}{}
		}
	}
	columns, err := selectColumns(scope, mask, plan.Fields)
	if err != nil {
		return resolved{}, err
	}
	out := resolved{table: scope.Table, format: plan.Format, columns: columns}
	if plan.ViewID != "" {
		out.pager = viewPager{views: s.views, viewID: plan.ViewID}
	} else {
		out.pager = filterPager{query: s.query, tableID: plan.TableID, filter: plan.Filter}
	}
	return out, nil
}

// runExport is the export job handler: it streams the resolved rows into the
// job's artifact and reports the row count and the stored artifact. The audit
// entry of the attempt is written here, not by the job framework: the outcome of
// an export is the produced artifact, which only this handler knows.
func (s *Service) runExport(ctx context.Context, run *jobs.Run) (map[string]any, error) {
	job := run.Job
	// The worker has no request: the identity of the job is the one the submit
	// request carried, and every read below re-evaluates its permissions instead
	// of trusting the job row.
	ctx = run.Context(ctx)
	plan, err := planFromParams(job.Params)
	if err != nil {
		return nil, err
	}
	if err := plan.normalize(); err != nil {
		return nil, err
	}
	result, err := s.exportArtifact(ctx, run, plan)
	if err != nil {
		s.recordAudit(ctx, ports.AuditEvent{
			Action: "export.fail", ResourceType: "export", ResourceID: job.ID,
			After: map[string]any{
				"table_id": plan.TableID, "format": plan.Format, "error": errorCodeOf(err),
			},
		})
		return nil, err
	}
	s.recordAudit(ctx, ports.AuditEvent{
		Action: "export.succeed", ResourceType: "export", ResourceID: job.ID,
		After: map[string]any{
			"table_id": plan.TableID, "format": plan.Format,
			"rows": result["rows"], "artifact_id": result["artifact_id"],
			"byte_size": result["byte_size"],
		},
	})
	return result, nil
}

// exportArtifact writes one export attempt: the resolved rows streamed into the
// job's artifact, reported as the row count and the stored artifact.
func (s *Service) exportArtifact(ctx context.Context, run *jobs.Run, plan exportPlan) (map[string]any, error) {
	job := run.Job
	source, err := s.resolve(ctx, plan)
	if err != nil {
		return nil, err
	}
	if err := run.Progress(0, "exporting"); err != nil {
		return nil, err
	}
	reader := newExportReader(ctx, source, s.batch(job.TenantID), run.Progress)
	// The encoder may hold a workbook open; the artifact store stops reading at
	// the first error, so the release belongs to the handler, not to the reader.
	defer reader.Close()
	artifact, err := run.Artifact(ctx, jobs.ArtifactInput{
		Kind:        jobs.ArtifactExport,
		Filename:    exportFilename(source.table.Name, plan.Format, s.clock.Now()),
		ContentType: contentTypeOf(plan.Format),
		Body:        reader,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		paramFormat:   plan.Format,
		"rows":        reader.Rows(),
		"artifact_id": artifact.ID,
		"byte_size":   artifact.ByteSize,
	}, nil
}

// batch is the page size of one export: the tenant's effective page limit,
// capped at exportBatch so one page stays small.
func (s *Service) batch(tenantID string) int {
	limit := exportBatch
	if s.limits != nil {
		if effective := s.limits.PageLimit(tenantID); effective > 0 && effective < limit {
			limit = effective
		}
	}
	if limit < 1 {
		limit = 1
	}
	return limit
}

// selectColumns resolves the columns of the file: the readable fields of the
// table in table order, narrowed by the view mask and by the caller's field
// selection. A selected field the caller may not read is a 403, exactly like
// the record list.
func selectColumns(scope records.ReadScope, mask map[string]struct{}, selection []string) ([]data.Field, error) {
	readable := make(map[string]struct{}, len(scope.Desc.ReadableFields))
	for _, fieldID := range scope.Desc.ReadableFields {
		readable[fieldID] = struct{}{}
	}
	var selected map[string]struct{}
	if len(selection) > 0 {
		selected = make(map[string]struct{}, len(selection))
		forbidden := make([]string, 0, 1)
		for _, fieldID := range selection {
			if _, ok := readable[fieldID]; !ok {
				forbidden = append(forbidden, fieldID)
				continue
			}
			selected[fieldID] = struct{}{}
		}
		if len(forbidden) > 0 {
			sort.Strings(forbidden)
			return nil, policy.FieldForbidden(forbidden)
		}
	}
	columns := make([]data.Field, 0, len(scope.Fields))
	for _, field := range scope.Fields {
		if _, ok := readable[field.ID]; !ok {
			continue
		}
		if mask != nil {
			if _, ok := mask[field.ID]; !ok {
				continue
			}
		}
		if selected != nil {
			if _, ok := selected[field.ID]; !ok {
				continue
			}
		}
		columns = append(columns, field)
	}
	return columns, nil
}

// filterPager reads the rows of a table through the query pipeline: the filter,
// the stored row predicate, the field trimming and the pagination are the ones
// every record list uses.
type filterPager struct {
	query   PageReader
	tableID string
	filter  map[string]any
}

func (p filterPager) page(ctx context.Context, offset *int, cursor string, limit int) (pageResult, error) {
	page, err := p.query.Page(ctx, p.tableID, query.Request{
		Filter: p.filter, Limit: limit, Offset: offset, Cursor: cursor,
	})
	if err != nil {
		return pageResult{}, err
	}
	return pageResult{rows: page.Items, next: page.NextCursor, total: page.Total}, nil
}

// viewPager reads the rows of a view through the view slice, so the view's
// filter, sort and field mask are applied by the code that owns them.
type viewPager struct {
	views  ViewReader
	viewID string
}

func (p viewPager) page(ctx context.Context, offset *int, cursor string, limit int) (pageResult, error) {
	page, err := p.views.Records(ctx, p.viewID, pagination.Form{
		Limit: limit, Offset: offset, Cursor: cursor,
	})
	if err != nil {
		return pageResult{}, err
	}
	return pageResult{rows: page.Items, next: page.NextCursor, total: page.Total}, nil
}

// exportFilename is the display name of the produced file. It carries the table
// name for a human reader; the artifact store sanitizes it and never uses it as
// a path.
func exportFilename(table, format string, at time.Time) string {
	name := table
	if name == "" {
		name = "export"
	}
	return fmt.Sprintf("export-%s-%s.%s", name, at.UTC().Format("20060102T150405Z"), format)
}

// contentTypeOf is the media type of one export format.
func contentTypeOf(format string) string {
	switch format {
	case FormatJSON:
		return "application/json"
	case FormatXLSX:
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	default:
		return "text/csv; charset=utf-8"
	}
}

// offsetPage is the offset envelope of the task list. It is declared here so
// the response shape of the list has one owner.
func offsetPage(items []Export, total int) any {
	if items == nil {
		items = []Export{}
	}
	return pagination.NewOffsetPage(items, total)
}
