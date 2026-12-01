package audit

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

type exportActor struct {
	UserID    string
	TenantID  string
	RequestID string
}

type exportFile struct {
	file *os.File
	Rows int
	Size int64
}

func (f *exportFile) Reader() io.Reader {
	_, _ = f.file.Seek(0, io.SeekStart)
	return f.file
}

func (f *exportFile) Close() {
	name := f.file.Name()
	_ = f.file.Close()
	_ = os.Remove(name)
}

// writeExportRow appends one CSV record and flushes it. A failure here is the
// temporary export file, not caller data, so it is an internal error.
func writeExportRow(writer *csv.Writer, record []string) error {
	if err := writer.Write(record); err != nil {
		return errs.Internal(err)
	}
	writer.Flush()
	return flushExport(writer)
}

// flushExport surfaces a buffered write failure that csv.Writer reports only
// after Flush.
func flushExport(writer *csv.Writer) error {
	if err := writer.Error(); err != nil {
		return errs.Internal(err)
	}
	return nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// prepareAuditExport writes the CSV to a temporary file so that a limit
// breach can still answer 422 instead of truncating an already started
// response. The export itself is audited before any byte is returned.
func (s *Service) prepareAuditExport(ctx context.Context, filter Filter, actor exportActor) (*exportFile, error) {
	tmp, err := os.CreateTemp("", "onp-audit-export-*.csv")
	if err != nil {
		return nil, errs.Internal(fmt.Errorf("create export file: %w", err))
	}
	out := &exportFile{file: tmp}
	cleanup := func() { out.Close() }

	counter := &countingWriter{w: tmp}
	writer := csv.NewWriter(counter)
	header := []string{"id", "tenant_id", "actor_id", "action", "resource_type",
		"resource_id", "before", "after", "request_id", "at"}
	if err := writeExportRow(writer, header); err != nil {
		cleanup()
		return nil, err
	}

	where, args := auditWhere(filter, nil)
	query := `SELECT id, COALESCE(tenant_id, ''), COALESCE(actor_id, ''), action, resource_type,
		resource_id, before_summary, after_summary, request_id, created_at
		FROM audit_logs ` + where + ` ORDER BY created_at DESC, id DESC`
	rows, err := s.pool.Query(ctx, query, args...)
	if _, mapped := db.One("audit log", Entry{}, err); mapped != nil {
		cleanup()
		return nil, mapped
	}
	defer rows.Close()

	rowsWritten := 0
	for rows.Next() {
		var entry Entry
		scanErr := rows.Scan(&entry.ID, &entry.TenantID, &entry.ActorID, &entry.Action,
			&entry.ResourceType, &entry.ResourceID, &entry.Before, &entry.After,
			&entry.RequestID, &entry.At)
		if _, err := db.One("audit log", entry, scanErr); err != nil {
			cleanup()
			return nil, err
		}
		rowsWritten++
		if rowsWritten > s.exportMaxRows {
			cleanup()
			return nil, s.exportTooLarge("rows")
		}
		record := []string{
			entry.ID, entry.TenantID, entry.ActorID, entry.Action, entry.ResourceType,
			entry.ResourceID, string(entry.Before), string(entry.After), entry.RequestID,
			entry.At.UTC().Format(time.RFC3339Nano),
		}
		for i := range record {
			record[i] = guardFormula(record[i])
		}
		if err := writeExportRow(writer, record); err != nil {
			cleanup()
			return nil, err
		}
		if counter.n > s.exportMaxBytes {
			cleanup()
			return nil, s.exportTooLarge("bytes")
		}
	}
	if _, err := db.One("audit log", Entry{}, rows.Err()); err != nil {
		cleanup()
		return nil, err
	}
	if err := flushExport(writer); err != nil {
		cleanup()
		return nil, err
	}

	out.Rows = rowsWritten
	out.Size = counter.n
	if err := s.recordExport(ctx, filter, actor, rowsWritten, counter.n); err != nil {
		cleanup()
		return nil, err
	}
	return out, nil
}

func (s *Service) exportTooLarge(reason string) error {
	err := errs.New("limit.export_too_large", http.StatusUnprocessableEntity,
		"export exceeds the synchronous limit; narrow the filter or time range")
	return errs.WithDetails(err, map[string]any{
		"max_rows": s.exportMaxRows, "max_bytes": s.exportMaxBytes, "exceeded": reason,
	})
}

func (s *Service) recordExport(ctx context.Context, filter Filter, actor exportActor, rows int, size int64) error {
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		event := ports.AuditEvent{
			TenantID: actor.TenantID, ActorID: actor.UserID,
			Action: "audit.export", ResourceType: "audit",
			RequestID: actor.RequestID,
			After:     map[string]any{"filters": filterSummary(filter), "rows": rows, "bytes": size},
		}
		return s.Record(ctx, tx, event)
	})
	if _, err := db.One("audit log", Entry{}, txErr); err != nil {
		return err
	}
	return nil
}

func filterSummary(f Filter) map[string]any {
	out := map[string]any{}
	if f.TenantID != "" {
		out["tenant_id"] = f.TenantID
	}
	if f.ActorID != "" {
		out["actor_id"] = f.ActorID
	}
	if f.ResourceType != "" {
		out["resource_type"] = f.ResourceType
	}
	if f.Action != "" {
		out["action"] = f.Action
	}
	if !f.From.IsZero() {
		out["from"] = f.From.UTC().Format(time.RFC3339Nano)
	}
	if !f.To.IsZero() {
		out["to"] = f.To.UTC().Format(time.RFC3339Nano)
	}
	return out
}

// guardFormula prefixes spreadsheet formula starters so exported cells stay
// inert when opened in a spreadsheet application.
func guardFormula(value string) string {
	if value == "" {
		return value
	}
	switch value[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + value
	}
	return value
}

// --- asynchronous export (F-PLT-005) ---

// auditExportFilterParam is the job parameter that carries the resolved filter.
const auditExportFilterParam = "filter"

// auditProgressEvery is how many written rows pass between two progress
// updates of an asynchronous export.
const auditProgressEvery = 1000

// auditExportHeader is the CSV header of an audit export. It is shared by the
// synchronous and the asynchronous path so the two files stay comparable.
var auditExportHeader = []string{"id", "tenant_id", "actor_id", "action", "resource_type",
	"resource_id", "before", "after", "request_id", "at"}

// AsyncRunner is the task framework the asynchronous export submits to and
// registers its handler on. *jobs.Service satisfies it.
type AsyncRunner interface {
	Submit(ctx context.Context, in jobs.SubmitInput) (jobs.Job, error)
	Register(kind jobs.Kind, handler jobs.Handler)
}

// AsyncExport is the asynchronous audit export: the administrator endpoint that
// submits the task and the job handler that produces the CSV artifact. It is a
// separate type because the job framework is an optional dependency of the
// audit slice - a composition without it keeps the synchronous export only.
type AsyncExport struct {
	service *Service
	runner  AsyncRunner
}

// AsyncExport installs the asynchronous export on the given job framework and
// returns the endpoint set that serves it.
func (s *Service) AsyncExport(runner AsyncRunner) *AsyncExport {
	out := &AsyncExport{service: s, runner: runner}
	if runner != nil {
		runner.Register(jobs.KindAuditExport, out.run)
	}
	return out
}

// Routes describes the asynchronous export endpoint.
func (e *AsyncExport) Routes() []httpx.Route {
	if e == nil {
		return nil
	}
	return []httpx.Route{
		httpx.Post("/admin/audit/exports", httpx.Endpoint(e.handleSubmit)),
	}
}

// asyncExportInput is the request body of the asynchronous export: the filter
// the synchronous export takes as query parameters, plus the tenant override a
// platform administrator may use.
type asyncExportInput struct {
	TenantID     string `json:"tenant_id"`
	ActorID      string `json:"actor_id"`
	ResourceType string `json:"resource_type"`
	Action       string `json:"action"`
	From         string `json:"from"`
	To           string `json:"to"`
}

// handleSubmit validates the filter and queues one audit export. The filter is
// resolved - including the tenant scope of the caller - before the job exists,
// so a tenant administrator can never widen the export by submitting a body.
func (e *AsyncExport) handleSubmit(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if e.runner == nil {
		return httpx.Result{}, errs.NotFound("audit export")
	}
	caller, err := adminCallerFrom(r.Context())
	if err != nil {
		return httpx.Result{}, err
	}
	var in asyncExportInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	filter, err := asyncFilter(in, caller)
	if err != nil {
		return httpx.Result{}, err
	}
	job, err := e.runner.Submit(r.Context(), jobs.SubmitInput{
		Type:   jobs.KindAuditExport,
		Params: map[string]any{auditExportFilterParam: filterSummary(filter)},
	})
	if err != nil {
		return httpx.Result{}, err
	}
	// The asynchronous audit export is an export of the platform audit log, so
	// it carries the same export.* trail as a table export (spec D3.7); the
	// audit.export entry keeps the filter and the produced size of the attempt.
	e.service.recordAsyncExport(r.Context(), job, ports.AuditEvent{
		Action: "export.submit", ResourceType: "export", ResourceID: job.ID,
		After: map[string]any{"format": "csv", "filter": filterSummary(filter)},
	})
	return httpx.Result{Status: http.StatusAccepted, Body: job}, nil
}

// recordAsyncExport writes the export.* entry of one asynchronous audit export
// attempt. The submit request has no business transaction of its own and the
// worker's artifact write is already committed, so the entry is written in its
// own transaction; a failure is logged rather than turned into an error of an
// attempt that already happened. It joins the tenant and actor the job carries,
// which is what the audit row of a worker-side write needs.
func (s *Service) recordAsyncExport(ctx context.Context, job jobs.Job, ev ports.AuditEvent) {
	ev.TenantID = job.TenantID
	ev.ActorID = job.CreatedBy
	ctx = context.WithoutCancel(ctx)
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return s.Record(ctx, tx, ev)
	})
	if txErr != nil {
		s.log.ErrorContext(ctx, "export audit entry was not recorded", "action", ev.Action, "error", txErr)
	}
}

// asyncFilter resolves the request body into the filter the job carries.
func asyncFilter(in asyncExportInput, caller adminCaller) (Filter, error) {
	tenant, err := scopedTenant(in.TenantID, caller)
	if err != nil {
		return Filter{}, err
	}
	filter := Filter{TenantID: tenant, ActorID: in.ActorID, ResourceType: in.ResourceType, Action: in.Action}
	if filter.From, err = parseTimeParam(in.From, "from"); err != nil {
		return Filter{}, err
	}
	if filter.To, err = parseTimeParam(in.To, "to"); err != nil {
		return Filter{}, err
	}
	return filter, validateRange(filter.From, filter.To)
}

// filterFromParams decodes the filter a job carries. The submit handler stored
// the resolved filter, so the worker only re-reads what was authorized.
func filterFromParams(params map[string]any) (Filter, error) {
	raw, ok := params[auditExportFilterParam].(map[string]any)
	if !ok {
		return Filter{}, errs.Invalid("the audit export job carries no filter")
	}
	text := func(key string) string {
		value, _ := raw[key].(string)
		return value
	}
	filter := Filter{
		TenantID: text("tenant_id"), ActorID: text("actor_id"),
		ResourceType: text("resource_type"), Action: text("action"),
	}
	var err error
	if filter.From, err = parseTimeParam(text("from"), "from"); err != nil {
		return Filter{}, err
	}
	if filter.To, err = parseTimeParam(text("to"), "to"); err != nil {
		return Filter{}, err
	}
	return filter, validateRange(filter.From, filter.To)
}

// run is the audit export job handler: it writes the CSV of the job's filter and
// stores it as the job's artifact, reporting progress by written rows.
func (e *AsyncExport) run(ctx context.Context, run *jobs.Run) (map[string]any, error) {
	filter, err := filterFromParams(run.Job.Params)
	if err != nil {
		return nil, err
	}
	rows, size, err := e.service.exportAuditCSV(ctx, filter, run)
	if err != nil {
		e.service.recordAsyncExport(ctx, run.Job, ports.AuditEvent{
			Action: "export.fail", ResourceType: "export", ResourceID: run.Job.ID,
			After: map[string]any{"format": "csv", "error": errorCodeOf(err)},
		})
		return nil, err
	}
	e.service.recordAsyncExport(ctx, run.Job, ports.AuditEvent{
		Action: "export.succeed", ResourceType: "export", ResourceID: run.Job.ID,
		After: map[string]any{"format": "csv", "rows": rows, "byte_size": size},
	})
	return map[string]any{"rows": rows, "byte_size": size}, nil
}

// errorCodeOf is the audit summary of a failed attempt: the API code, never the
// message, which could quote a filtered audit row.
func errorCodeOf(err error) string {
	if typed, ok := errs.As(err); ok {
		return typed.Code
	}
	return "internal.error"
}

// exportAuditCSV writes the filtered audit log to a temporary CSV and stores it
// as the job artifact. The file is written incrementally and removed afterwards:
// a million row audit log never sits in memory and a failed attempt leaves no
// downloadable output behind.
func (s *Service) exportAuditCSV(ctx context.Context, filter Filter, run *jobs.Run) (int, int64, error) {
	total, err := s.countAudit(ctx, filter)
	if err != nil {
		return 0, 0, err
	}
	tmp, err := os.CreateTemp("", "onp-audit-export-*.csv")
	if err != nil {
		return 0, 0, errs.Internal(fmt.Errorf("create export file: %w", err))
	}
	defer func() {
		name := tmp.Name()
		_ = tmp.Close()
		_ = os.Remove(name)
	}()
	counter := &countingWriter{w: tmp}
	writer := csv.NewWriter(counter)
	if err := writeExportRow(writer, auditExportHeader); err != nil {
		return 0, 0, err
	}
	where, args := auditWhere(filter, nil)
	rows, err := s.pool.Query(ctx, `SELECT id, COALESCE(tenant_id, ''), COALESCE(actor_id, ''), action, resource_type,
		resource_id, before_summary, after_summary, request_id, created_at
		FROM audit_logs `+where+` ORDER BY created_at DESC, id DESC`, args...)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	written := 0
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		var entry Entry
		scanErr := rows.Scan(&entry.ID, &entry.TenantID, &entry.ActorID, &entry.Action,
			&entry.ResourceType, &entry.ResourceID, &entry.Before, &entry.After,
			&entry.RequestID, &entry.At)
		if _, err := db.One("audit log", entry, scanErr); err != nil {
			return 0, 0, err
		}
		record := []string{
			entry.ID, entry.TenantID, entry.ActorID, entry.Action, entry.ResourceType,
			entry.ResourceID, string(entry.Before), string(entry.After), entry.RequestID,
			entry.At.UTC().Format(time.RFC3339Nano),
		}
		for index := range record {
			record[index] = guardFormula(record[index])
		}
		if err := writeExportRow(writer, record); err != nil {
			return 0, 0, err
		}
		written++
		if written%auditProgressEvery == 0 {
			if err := run.Progress(percentOf(written, total), "exporting"); err != nil {
				return 0, 0, err
			}
		}
	}
	if _, err := db.One("audit log", Entry{}, rows.Err()); err != nil {
		return 0, 0, err
	}
	if err := flushExport(writer); err != nil {
		return 0, 0, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return 0, 0, errs.Internal(fmt.Errorf("rewind export file: %w", err))
	}
	artifact, err := run.Artifact(ctx, jobs.ArtifactInput{
		Kind:        jobs.ArtifactAuditExport,
		Filename:    "audit-" + s.clock.Now().UTC().Format("20060102T150405Z") + ".csv",
		ContentType: "text/csv; charset=utf-8",
		Body:        tmp,
	})
	if err != nil {
		return 0, 0, err
	}
	actor := exportActor{TenantID: run.Job.TenantID, UserID: run.Job.CreatedBy}
	if err := s.recordExport(ctx, filter, actor, written, artifact.ByteSize); err != nil {
		return 0, 0, err
	}
	return written, artifact.ByteSize, nil
}

// countAudit counts the rows the filter selects, which is what the progress
// shares of the export are computed against.
func (s *Service) countAudit(ctx context.Context, filter Filter) (int, error) {
	where, args := auditWhere(filter, nil)
	var total int
	err := s.pool.QueryRow(ctx, "SELECT count(*) FROM audit_logs "+where, args...).Scan(&total)
	if _, err := db.One("audit log", total, err); err != nil {
		return 0, err
	}
	return total, nil
}

// percentOf renders the completion of written out of total, capped below 100
// so a finished export is only reported complete by the job framework.
func percentOf(written, total int) int {
	if total <= 0 {
		return 0
	}
	percent := written * 100 / total
	if percent > 99 {
		percent = 99
	}
	return percent
}
