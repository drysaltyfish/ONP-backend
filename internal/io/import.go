package io

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	stdio "io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5"
)

// The multipart form field names of the upload endpoint. They are the contract
// of docs/api/openapi.yaml and docs/imports-exports.md.
const (
	fieldFile                 = "file"
	fieldFormat               = "format"
	fieldSheet                = "sheet"
	fieldMapping              = "mapping"
	fieldDryRun               = "dry_run"
	fieldIgnoreUnknownHeaders = "ignore_unknown_headers"
	// maxFormFieldBytes bounds a non-file form field. A mapping of a thousand
	// headers is still far below it; an upload cannot smuggle a second file in.
	maxFormFieldBytes = 1 << 20
)

// upload is one staged multipart request.
type upload struct {
	// Path is the staged file inside the artifact root. It is a server-minted
	// path; the caller's filename is display only.
	Path     string
	Filename string
	Bytes    int64
	SHA256   string
	Format   string
	// Sheet is the chosen worksheet of an xlsx upload. An empty name is only
	// valid for a workbook with a single worksheet.
	Sheet   string
	Mapping map[string]string
	DryRun  bool
	// IgnoreUnknown skips a header that maps to no field.
	IgnoreUnknown bool
}

// Submit stages one multipart upload, validates the file and queues the import
// job. Everything a caller can get wrong is answered here, by the POST, instead
// of by a job that fails a second later: the format, the header mapping, the
// file size and the row count.
func (s *Service) Submit(ctx context.Context, tableID string, r *http.Request) (jobs.Job, error) {
	// The write scope authorizes record:create and supplies the fields the
	// mapping is resolved against.
	scope, err := s.imports.WriteScope(ctx, tableID)
	if err != nil {
		return jobs.Job{}, err
	}
	tenantID := scope.Sub.TenantID
	staged, err := s.stage(ctx, tenantID, r)
	if err != nil {
		return jobs.Job{}, err
	}
	// From here on the staged bytes belong to the job; a failure before the job
	// exists must not leave them behind.
	keep := false
	defer func() {
		if !keep {
			s.discardStaged(ctx, staged.Path)
		}
	}()
	if err := checkImportFormat(staged.Format); err != nil {
		return jobs.Job{}, err
	}
	src, err := openSource(staged.Path, staged.Format, staged.Sheet, scope.Fields, staged.Mapping, staged.IgnoreUnknown, s.registry)
	if err != nil {
		return jobs.Job{}, err
	}
	rows, countErr := src.count(s.importRows(tenantID))
	resolved := src.resolvedMapping()
	src.close()
	if countErr != nil {
		return jobs.Job{}, countErr
	}
	if rows == 0 {
		return jobs.Job{}, errs.Invalid("the file contains no data row")
	}
	job, err := s.jobs.Submit(ctx, jobs.SubmitInput{
		Type: jobs.KindImport,
		Params: map[string]any{
			"table_id":               scope.Table.ID,
			"format":                 staged.Format,
			"sheet":                  staged.Sheet,
			"filename":               staged.Filename,
			"file_path":              staged.Path,
			"file_bytes":             staged.Bytes,
			"file_sha256":            staged.SHA256,
			"mapping":                resolved,
			"dry_run":                staged.DryRun,
			"ignore_unknown_headers": staged.IgnoreUnknown,
			"rows":                   rows,
		},
	})
	if err != nil {
		return jobs.Job{}, err
	}
	keep = true
	s.recordAudit(ctx, ports.AuditEvent{
		Action: "import.submit", ResourceType: "import", ResourceID: job.ID,
		After: map[string]any{
			"table_id": scope.Table.ID, "format": staged.Format, "sheet": staged.Sheet,
			"filename": staged.Filename, "file_sha256": staged.SHA256,
			"file_bytes": staged.Bytes, "rows": rows, "dry_run": staged.DryRun,
			"columns": len(resolved),
		},
	})
	return job, nil
}

// stage reads the multipart request into one file under the staging root and
// collects the form fields. The file is streamed and hashed while it is copied,
// so a large upload never sits in memory.
func (s *Service) stage(ctx context.Context, tenantID string, r *http.Request) (upload, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return upload{}, errs.Invalid("the request must be multipart/form-data")
	}
	dir, err := s.stageDir(tenantID)
	if err != nil {
		return upload{}, err
	}
	s.sweepStaging(dir)
	limit := s.importFileBytes(tenantID)
	out := upload{Format: FormatCSV}
	var file *os.File
	var digest hash.Hash
	cleanup := func() {
		if file != nil {
			file.Close()
		}
		if out.Path != "" {
			s.discardStaged(ctx, out.Path)
		}
	}
	for {
		part, partErr := reader.NextPart()
		if errors.Is(partErr, stdio.EOF) {
			break
		}
		if partErr != nil {
			cleanup()
			return upload{}, errs.Invalid("the multipart body is malformed")
		}
		name := part.FormName()
		switch name {
		case fieldFile:
			if file != nil {
				part.Close()
				cleanup()
				return upload{}, errs.Invalid("the request carries more than one file")
			}
			out.Filename = displayFilename(part.FileName())
			path, created, createErr := s.newStagedPath(dir)
			if createErr != nil {
				part.Close()
				cleanup()
				return upload{}, createErr
			}
			file = created
			out.Path = path
			digest = sha256.New()
			written, copyErr := stdio.Copy(stdio.MultiWriter(file, digest), stdio.LimitReader(part, limit+1))
			part.Close()
			if copyErr != nil {
				cleanup()
				return upload{}, copyErr
			}
			if written > limit {
				cleanup()
				return upload{}, errFileExceeded(written, limit)
			}
			out.Bytes = written
			out.SHA256 = hex.EncodeToString(digest.Sum(nil))
		case fieldFormat:
			value, readErr := readField(part)
			if readErr != nil {
				cleanup()
				return upload{}, readErr
			}
			out.Format = strings.ToLower(strings.TrimSpace(value))
		case fieldSheet:
			value, readErr := readField(part)
			if readErr != nil {
				cleanup()
				return upload{}, readErr
			}
			out.Sheet = strings.TrimSpace(value)
		case fieldMapping:
			value, readErr := readField(part)
			if readErr != nil {
				cleanup()
				return upload{}, readErr
			}
			mapping, decodeErr := decodeMapping(value)
			if decodeErr != nil {
				cleanup()
				return upload{}, decodeErr
			}
			out.Mapping = mapping
		case fieldDryRun:
			value, readErr := readField(part)
			if readErr != nil {
				cleanup()
				return upload{}, readErr
			}
			out.DryRun = parseBoolField(value)
		case fieldIgnoreUnknownHeaders:
			value, readErr := readField(part)
			if readErr != nil {
				cleanup()
				return upload{}, readErr
			}
			out.IgnoreUnknown = parseBoolField(value)
		default:
			// An unknown form field is ignored rather than refused: a client that
			// sends a label must not fail the upload.
			_, _ = stdio.Copy(stdio.Discard, stdio.LimitReader(part, maxFormFieldBytes))
		}
		part.Close()
	}
	if file == nil {
		cleanup()
		return upload{}, errs.Invalid("the request carries no file")
	}
	if closeErr := file.Close(); closeErr != nil {
		s.discardStaged(ctx, out.Path)
		return upload{}, closeErr
	}
	file = nil
	if out.Format == "" {
		out.Format = FormatCSV
	}
	return out, nil
}

// readField reads one non-file form field with a hard size cap.
func readField(part *multipart.Part) (string, error) {
	raw, err := stdio.ReadAll(stdio.LimitReader(part, maxFormFieldBytes+1))
	if err != nil {
		return "", errs.Invalid("the form field could not be read")
	}
	if len(raw) > maxFormFieldBytes {
		return "", errs.Invalid("a form field is too large")
	}
	return string(raw), nil
}

// decodeMapping parses the mapping form field, which is a JSON object of header
// to field id (or field name).
func decodeMapping(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var mapping map[string]string
	if err := json.Unmarshal([]byte(trimmed), &mapping); err != nil {
		return nil, errMappingInvalid("mapping must be a JSON object of header to field id", nil)
	}
	return mapping, nil
}

// parseBoolField reads a form boolean the way a browser form and a script both
// spell it.
func parseBoolField(raw string) bool {
	value, err := strconv.ParseBool(strings.TrimSpace(raw))
	return err == nil && value
}

// displayFilename is the sanitized display name of the uploaded file. It never
// reaches a disk path: the staged file is named by its own identifier.
func displayFilename(name string) string {
	base := name
	if index := strings.LastIndexAny(base, "\\/"); index >= 0 {
		base = base[index+1:]
	}
	base = strings.TrimSpace(strings.TrimLeft(base, "."))
	if base == "" {
		return "import.csv"
	}
	if len(base) > 120 {
		base = base[:120]
	}
	return base
}

// stageDir is the staging directory of one tenant.
func (s *Service) stageDir(tenantID string) (string, error) {
	if !jobs.SafeSegment(tenantID) {
		return "", errs.Internal(errors.New("io: unsafe staging segment"))
	}
	dir := filepath.Join(s.dir, "staging", tenantID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", err
	}
	return dir, nil
}

// newStagedPath creates one empty staged file and returns its path.
func (s *Service) newStagedPath(dir string) (string, *os.File, error) {
	id := s.ids.New()
	if !jobs.SafeSegment(id) {
		return "", nil, errs.Internal(errors.New("io: unsafe staging identifier"))
	}
	path := filepath.Join(dir, id+".csv")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return "", nil, err
	}
	return path, file, nil
}

// sweepStaging removes staged uploads older than stagingTTL. It runs at the
// start of an upload, so a leaked file is reclaimed without a background loop;
// a failure is logged and never fails the upload.
func (s *Service) sweepStaging(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	deadline := s.now().Add(-stagingTTL)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil || info.ModTime().After(deadline) {
			continue
		}
		if removeErr := os.Remove(filepath.Join(dir, entry.Name())); removeErr != nil && !os.IsNotExist(removeErr) {
			s.log.Warn("staged import could not be removed", "path", entry.Name(), "error", removeErr)
		}
	}
}

// underStaging reports whether a path is inside the staging root. Every path a
// worker opens or deletes goes through it, so a corrupted job parameter cannot
// point the slice at an arbitrary file.
func (s *Service) underStaging(path string) bool {
	if path == "" {
		return false
	}
	root := filepath.Join(s.dir, "staging")
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// removeStaged deletes one staged file, ignoring a missing one. The terminal
// outcome of the job decides when it runs (see stagedInput.Release); a failure
// is returned so the caller can decide whether it is a warning (an upload that
// never became a job) or an error (the release of a finished attempt).
func (s *Service) removeStaged(ctx context.Context, path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// discardStaged removes one staged file whose job never came to exist and logs
// a failure: the byte is not the outcome of a request, so the request itself
// must not fail because of it. The 24h staging sweep is the last resort.
func (s *Service) discardStaged(ctx context.Context, path string) {
	if err := s.removeStaged(ctx, path); err != nil {
		s.log.WarnContext(ctx, "staged import could not be removed", "path", path, "error", err)
	}
}

// recordAudit appends one import audit entry in its own transaction. It is used
// for the events that have no business transaction to join (submit, fail,
// cancel, a dry run); the confirmed import writes its success entry inside the
// rows' transaction instead.
func (s *Service) recordAudit(ctx context.Context, ev ports.AuditEvent) {
	// The cancellation path reaches here with a cancelled context; the audit
	// entry is the record of the rollback, so it must still be written.
	ctx = context.WithoutCancel(ctx)
	err := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return s.auditor.Record(ctx, tx, ev)
	})
	if err != nil {
		s.log.ErrorContext(ctx, "import audit entry was not recorded", "action", ev.Action, "error", err)
	}
}

// importParams is the decoded job input of one import.
type importParams struct {
	TableID       string
	Format        string
	Sheet         string
	Filename      string
	Path          string
	Bytes         int64
	SHA256        string
	Mapping       map[string]string
	DryRun        bool
	IgnoreUnknown bool
	Rows          int64
}

// paramsOf decodes the job parameters. A missing required member is a job
// failure, not a silent default: the parameters were written by this package.
func paramsOf(raw map[string]any) (importParams, error) {
	out := importParams{
		TableID:       stringParam(raw, "table_id"),
		Format:        stringParam(raw, "format"),
		Sheet:         stringParam(raw, "sheet"),
		Filename:      stringParam(raw, "filename"),
		Path:          stringParam(raw, "file_path"),
		SHA256:        stringParam(raw, "file_sha256"),
		DryRun:        boolParam(raw, "dry_run"),
		IgnoreUnknown: boolParam(raw, "ignore_unknown_headers"),
		Bytes:         intParam(raw, "file_bytes"),
		Rows:          intParam(raw, "rows"),
		Mapping:       mappingParam(raw, "mapping"),
	}
	if out.TableID == "" || out.Path == "" {
		return out, errs.Internal(errors.New("io: the import job parameters are incomplete"))
	}
	if out.Format == "" {
		out.Format = FormatCSV
	}
	return out, nil
}

func boolParam(raw map[string]any, key string) bool {
	value, _ := raw[key].(bool)
	return value
}

func intParam(raw map[string]any, key string) int64 {
	switch value := raw[key].(type) {
	case float64:
		return int64(value)
	case int64:
		return value
	case int:
		return int64(value)
	case json.Number:
		parsed, err := value.Int64()
		if err != nil {
			return 0
		}
		return parsed
	default:
		return 0
	}
}

func mappingParam(raw map[string]any, key string) map[string]string {
	nested, ok := raw[key].(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(nested))
	for header, value := range nested {
		if fieldID, ok := value.(string); ok {
			out[header] = fieldID
		}
	}
	return out
}

// runImport is the job handler of jobs.KindImport: it reopens the staged file,
// re-authorizes the caller and either reports or writes.
//
// Two rules of the attempt live here. The context is run.Context: the worker has
// no request, and the tenant, the actor and the request id all come from the job.
// The staged bytes are handed to the framework as the Staging of the attempt,
// which is released only after the terminal state was written: a failed attempt
// keeps the upload so POST /v1/jobs/{id}/retry can re-run it, every other outcome
// removes it. Every failure path leaves one import.fail or import.cancel entry
// behind, so a failed dry run and an early exit are as visible as a failed write.
func (s *Service) runImport(ctx context.Context, run *jobs.Run) (result map[string]any, err error) {
	ctx = run.Context(ctx)
	var (
		params  importParams
		written int
	)
	defer func() {
		if err == nil {
			return
		}
		after := map[string]any{"error": errorCodeOf(err)}
		if params.TableID != "" {
			after["table_id"] = params.TableID
		}
		if params.SHA256 != "" {
			after["file_sha256"] = params.SHA256
		}
		action := "import.fail"
		if ctx.Err() != nil {
			// The attempt stopped early: was it an API cancel, or a lease that a
			// newer attempt took over? A superseded attempt wrote nothing that
			// anyone cancelled, so it leaves no business audit behind.
			if owned, ownErr := run.Lease().Owned(context.WithoutCancel(ctx)); ownErr == nil && !owned {
				return
			}
			// The import was cancelled: the transaction rolled back, and the
			// number that matters is how many rows it had already written.
			action = "import.cancel"
			after["rows"] = written
		}
		s.recordAudit(ctx, ports.AuditEvent{
			Action: action, ResourceType: "import", ResourceID: run.Job.ID, After: after,
		})
	}()

	params, err = paramsOf(run.Job.Params)
	if params.Path != "" && s.underStaging(params.Path) {
		run.KeepStaging(stagedInput{svc: s, path: params.Path})
	}
	if err != nil {
		return nil, err
	}
	// The path was written by Submit, but a job parameter is data: the worker
	// only ever opens a file inside its own staging root.
	if !s.underStaging(params.Path) {
		return nil, errs.Internal(errors.New("io: the staged upload is outside the staging root"))
	}
	if err := checkImportFormat(params.Format); err != nil {
		return nil, err
	}
	if params.DryRun {
		return s.dryRun(ctx, run, params)
	}
	return s.confirm(ctx, run, params, &written)
}

// progressOf maps a completed row count onto the job progress range.
func progressOf(done, total int64, ceiling int) int {
	if total <= 0 {
		return ceiling
	}
	percent := int(done * int64(ceiling) / total)
	if percent > ceiling {
		return ceiling
	}
	return percent
}

// dryRun validates every row and stores the error report. It writes nothing.
func (s *Service) dryRun(ctx context.Context, run *jobs.Run, params importParams) (map[string]any, error) {
	scope, err := s.imports.WriteScope(ctx, params.TableID)
	if err != nil {
		return nil, err
	}
	src, err := openSource(params.Path, params.Format, params.Sheet, scope.Fields, params.Mapping, params.IgnoreUnknown, s.registry)
	if err != nil {
		return nil, err
	}
	defer src.close()
	names := fieldNames(scope.Fields)
	report := &report{}
	// A derived mapping reports a repeated header instead of silently binding
	// the last column: the dry run is where the caller looks before importing.
	for _, conflict := range src.warnings() {
		report.warn(0, conflict.Header, "duplicate_header", conflict.Reason)
	}
	var fileRows []int
	next := func() (map[string]any, bool, error) {
		for {
			record, ok, nextErr := src.next()
			if nextErr != nil || !ok {
				return nil, false, nextErr
			}
			row, cellErr := src.values(record)
			if cellErr != nil {
				report.add(src.at(), cellErr.Column, "validation.invalid", cellErr.Reason)
				continue
			}
			fileRows = append(fileRows, src.at())
			return row, true, nil
		}
	}
	result, err := s.imports.BulkValidate(ctx, params.TableID, records.BulkValidateInput{
		Rows: next,
		OnInvalid: func(index int, cause error) {
			row := index
			if index-1 < len(fileRows) {
				row = fileRows[index-1]
			}
			for _, entry := range entriesOf(cause, names) {
				report.add(row, entry.Column, entry.Code, entry.Reason)
			}
		},
		Checkpoint: func(done int) error {
			return run.Progress(progressOf(int64(done), params.Rows, 90), "validating")
		},
	})
	if err != nil {
		return nil, err
	}
	if src.at() == 0 {
		return nil, errs.Invalid("the file contains no data row")
	}
	artifact, err := run.Artifact(ctx, jobs.ArtifactInput{
		Kind:        jobs.ArtifactDryRunReport,
		Filename:    reportName(params.Filename),
		ContentType: "text/csv; charset=utf-8",
		Body:        report.reader(),
	})
	if err != nil {
		return nil, err
	}
	s.recordAudit(ctx, ports.AuditEvent{
		Action: "import.succeed", ResourceType: "import", ResourceID: run.Job.ID,
		After: map[string]any{
			"table_id": params.TableID, "dry_run": true, "rows": src.at(),
			"error_count": len(report.entries), "artifact_id": artifact.ID,
		},
	})
	return map[string]any{
		"dry_run": true, "rows": src.at(), "valid": result.Checked - result.Invalid,
		"error_count": len(report.entries), "artifact_id": artifact.ID,
	}, nil
}

// confirm writes every row in one transaction. A rejected row, a cancelled job
// or a lost connection rolls the whole import back; written reports how many rows
// the rollback undid, which is what import.cancel records.
func (s *Service) confirm(ctx context.Context, run *jobs.Run, params importParams, written *int) (map[string]any, error) {
	scope, err := s.imports.WriteScope(ctx, params.TableID)
	if err != nil {
		return nil, err
	}
	src, err := openSource(params.Path, params.Format, params.Sheet, scope.Fields, params.Mapping, params.IgnoreUnknown, s.registry)
	if err != nil {
		return nil, err
	}
	defer src.close()
	next := func() (map[string]any, bool, error) {
		record, ok, nextErr := src.next()
		if nextErr != nil || !ok {
			return nil, false, nextErr
		}
		row, cellErr := src.values(record)
		if cellErr != nil {
			return nil, false, errRowColumn(src.at(), cellErr.Column, cellErr.Reason)
		}
		return row, true, nil
	}
	result, err := s.imports.BulkCreate(ctx, params.TableID, records.BulkCreateInput{
		Rows:   next,
		Reason: "import",
		// The import holds the table row lock until commit. The bound is passed
		// explicitly so the policy is visible where the write is issued, not only
		// in the framework default.
		LockTimeout: importLockTimeout,
		Checkpoint: func(done int) error {
			if written != nil {
				*written = done
			}
			return run.Progress(progressOf(int64(done), params.Rows, 99), "writing")
		},
		Audit: &ports.AuditEvent{
			Action: "import.succeed", ResourceType: "import", ResourceID: run.Job.ID,
			After: map[string]any{
				"table_id": params.TableID, "dry_run": false,
				"file_sha256": params.SHA256, "rows": params.Rows,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"dry_run": false, "created": result.Created,
		"seq_from": result.SeqFrom, "seq_to": result.SeqTo,
	}, nil
}

// errorCodeOf is the audit summary of a failure: the API code, never the
// message, because a message may quote a cell value.
func errorCodeOf(err error) string {
	if typed, ok := errs.As(err); ok {
		return typed.Code
	}
	return "internal.error"
}

// reportName is the artifact name of one dry-run report.
func reportName(filename string) string {
	base := strings.TrimSuffix(displayFilename(filename), filepath.Ext(filename))
	if base == "" {
		base = "import"
	}
	return base + "-report.csv"
}
