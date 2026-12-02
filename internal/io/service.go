// Package io owns the data in/out slice of the service: the asynchronous export
// pipeline that turns a table, a view or a filter into a downloadable job
// artifact, and the task endpoints around it.
//
// An export never runs in the request thread. POST /v1/tables/{id}/exports
// validates the request and probes one row through the record read pipeline
// before it submits a job, so an unreadable table, an unknown field, a filter
// the compiler refuses or an unsupported format is a 4xx without a job row. The
// job handler then streams the rows through the same pipeline the record list
// uses - row predicate, field trimming, view mask - into the artifact store, so
// an export can never become a privilege escalation.
//
// The import half of the slice (ticket 14) lives in import.go; the two
// directions share only the model and the encoder seam of this file set.
package io

import (
	"context"
	"errors"
	"log/slog"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/views"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ReadScopeReader resolves the read scope of one table: the table, its active
// fields and the caller's authorization description (records.Service).
type ReadScopeReader interface {
	ReadScope(ctx context.Context, tableID string) (records.ReadScope, error)
}

// PageReader is the record read pipeline the filter export pages through
// (query.Service).
type PageReader interface {
	Page(ctx context.Context, tableID string, req query.Request) (query.Page, error)
}

// ViewReader is the view slice: the export reuses the view read so the filter,
// the sort and the field mask are the ones the view actually applies
// (views.Service).
type ViewReader interface {
	Get(ctx context.Context, viewID string) (views.View, error)
	Records(ctx context.Context, viewID string, form pagination.Form) (views.Page, error)
}

// JobRunner is the task framework the export submits to and registers its
// handler on (jobs.Service).
type JobRunner interface {
	Submit(ctx context.Context, in jobs.SubmitInput) (jobs.Job, error)
	Get(ctx context.Context, id string) (jobs.Job, error)
	// List pages the tasks of one table. The projection of a job row belongs to
	// the framework: this slice reads it here instead of carrying a second copy
	// of the columns (ticket 26, item 3).
	List(ctx context.Context, filter jobs.Filter) ([]jobs.Job, int, error)
	Register(kind jobs.Kind, handler jobs.Handler)
	// GuardRetry installs the input check of a retry: an import whose staged
	// upload is gone cannot be re-run.
	GuardRetry(kind jobs.Kind, guard jobs.RetryGuard)
}

// ImportWriter is the record write seam of the import half: the write scope the
// header mapping is resolved against, and the two bulk entries the job runs.
// *records.Service implements it, so an import inherits the single write path
// (validation, unique values, row predicate, sequence allocation) instead of
// owning a second one.
type ImportWriter interface {
	WriteScope(ctx context.Context, tableID string) (records.WriteScope, error)
	BulkCreate(ctx context.Context, tableID string, in records.BulkCreateInput) (records.BulkCreateResult, error)
	BulkValidate(ctx context.Context, tableID string, in records.BulkValidateInput) (records.BulkValidateResult, error)
}

// Deps is the composition input of the export slice.
type Deps struct {
	Pool *pgxpool.Pool
	// Log, Clock and IDs are injectable for deterministic replay.
	Log   *slog.Logger
	Clock clock.Clock
	IDs   idgen.Generator
	// Records resolves the read scope, Query pages the filtered rows and Views
	// pages a view: all three are the production read paths, so an export
	// inherits their authorization.
	Records ReadScopeReader
	Query   PageReader
	Views   ViewReader
	// Jobs is the task framework; the export handler is registered on it.
	Jobs JobRunner
	// Limits supplies limit.page_size, which bounds one export batch.
	Limits pagination.LimitProvider
	// Imports is the record write path of the import half. A nil value keeps the
	// export endpoints usable and makes an import submission fail.
	Imports ImportWriter
	// Config supplies limit.import_file_bytes and limit.import_rows, which the
	// upload handler reads per request so both are hot-updatable.
	Config *configsvc.Service
	// Audit receives the import events that have no business transaction to
	// join (submit, fail, cancel and a dry run).
	Audit ports.AuditSink
	// Dir is the artifact root; the staged uploads live under its staging/
	// directory. Empty falls back to jobs.ArtifactDir(Dir).
	Dir string
	// Registry is the field type registry. It is required: the header mapping
	// (which types the server maintains) and the write path normalize with the
	// same declarations, so an export/import can never disagree with the record
	// service about a field type (ticket 06).
	Registry *fieldtype.Registry
}

// Service is the export slice.
type Service struct {
	pool     *pgxpool.Pool
	log      *slog.Logger
	clock    clock.Clock
	ids      idgen.Generator
	records  ReadScopeReader
	imports  ImportWriter
	query    PageReader
	views    ViewReader
	jobs     JobRunner
	limits   pagination.LimitProvider
	config   *configsvc.Service
	auditor  ports.Auditor
	dir      string
	registry *fieldtype.Registry
}

// New builds the export service and registers its job handler.
//
// The job framework and the field type registry are required: the endpoints of
// this slice exist only to queue and run tasks, and the header mapping and the
// write path normalize with the same declarations as the record service. Both
// are constructor input and neither closes a dependency cycle, so a missing one
// fails here instead of becoming a request-time 500 (ticket 39).
func New(d Deps) (*Service, error) {
	if d.Jobs == nil {
		return nil, errors.New("io: the job framework is required")
	}
	if d.Registry == nil {
		return nil, errors.New("io: a field type registry is required")
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	s := &Service{
		pool: d.Pool, log: log, clock: clock.Or(d.Clock), ids: idgen.Or(d.IDs),
		records: d.Records, imports: d.Imports, query: d.Query, views: d.Views,
		jobs: d.Jobs, limits: d.Limits, config: d.Config,
		auditor:  ports.NewAuditor(ports.AuditOr(d.Audit, log), clock.Or(d.Clock), log),
		dir:      jobs.ArtifactDir(d.Dir),
		registry: d.Registry,
	}
	// The handlers are registered here, not by the composition root: the
	// endpoint and the worker are one capability, and a process that mounts
	// an endpoint without its handler only accepts jobs it can never run.
	d.Jobs.Register(jobs.KindExport, s.runExport)
	d.Jobs.Register(jobs.KindImport, s.runImport)
	d.Jobs.GuardRetry(jobs.KindImport, s.guardImportRetry)
	return s, nil
}

// Routes describes the export endpoints. The download itself is the artifact
// content endpoint of the task framework; this slice never serves bytes.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Post("/tables/{table_id}/exports", httpx.Endpoint(s.handleSubmit)),
		httpx.Get("/tables/{table_id}/exports", httpx.Endpoint(s.handleList)),
		httpx.Get("/exports/{export_id}", httpx.Endpoint(s.handleGet)),

		httpx.Get("/tables/{table_id}/imports", httpx.Endpoint(s.handleImportList)),
		httpx.Post("/tables/{table_id}/imports", s.handleImportSubmit).Multipart(ProtocolMaxUploadBytes),
		httpx.Get("/imports/{import_id}", httpx.Endpoint(s.handleImportGet)),
	}
}
