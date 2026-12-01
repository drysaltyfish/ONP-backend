package io

import (
	"net/http"
	"sort"
	"strconv"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// --- export errors (ticket 15) ---

// errField is the validation failure of one request member: the shared error
// envelope with the offending field named in details.fields.
func errField(field, reason string) *errs.Error {
	return errs.Fields(reason, []map[string]any{errs.FieldError(field, reason)})
}

// errNotFound reports a resource of this slice that does not exist, belongs to
// another tenant or is not the kind of task this endpoint serves.
func errNotFound(resource string) *errs.Error {
	return errs.NotFound(resource)
}

// errFieldForbidden reports a field selection the caller may not read. The
// answer is the same whether the field does not exist or is unreadable, so the
// error cannot be used to probe the schema.
func errFieldForbidden(fields []string) *errs.Error {
	sort.Strings(fields)
	e := errs.New("field.forbidden", http.StatusForbidden, "field is not readable")
	e.Details = map[string]any{"fields": fields}
	return e
}

// --- import errors (ticket 14) ---

// errFileExceeded reports an upload past limit.import_file_bytes. It is a 413
// because the transport refused the size, not because the content is invalid.
func errFileExceeded(size, limit int64) *errs.Error {
	e := errs.New("limit.import_file_exceeded", http.StatusRequestEntityTooLarge,
		"the uploaded file exceeds limit.import_file_bytes")
	e.Details = map[string]any{"resource": "limit.import_file_bytes", "current": size, "limit": limit}
	return e
}

// errRowsExceeded reports a file with more data rows than limit.import_rows.
func errRowsExceeded(rows, limit int64) *errs.Error {
	e := errs.New("limit.import_rows_exceeded", http.StatusUnprocessableEntity,
		"the file has more rows than limit.import_rows")
	e.Details = map[string]any{"resource": "limit.import_rows", "current": rows, "limit": limit}
	return e
}

// errMappingInvalid reports a header mapping the import cannot resolve. The
// details name every offending header or field so a client can fix the request
// without guessing.
func errMappingInvalid(message string, fields []map[string]any) *errs.Error {
	e := errs.New("validation.mapping_invalid", http.StatusUnprocessableEntity, message)
	if len(fields) > 0 {
		e.Details = map[string]any{"fields": fields}
	}
	return e
}

// errFormatUnsupported reports an import format this milestone does not read.
func errFormatUnsupported(format string) *errs.Error {
	e := errs.Invalid("format is not supported: " + format)
	e.Details = map[string]any{"field": "format", "supported": []string{FormatCSV, FormatXLSX}}
	return e
}

// checkImportFormat refuses a format this slice cannot read. It runs at submit
// time and again in the worker, because a job parameter is data and a job may
// outlive the code that wrote it.
func checkImportFormat(format string) error {
	switch format {
	case FormatCSV, FormatXLSX:
		return nil
	default:
		return errFormatUnsupported(format)
	}
}

// errSheetRequired reports a workbook with several worksheets and no explicit
// choice. Importing the wrong sheet silently would be worse than asking.
func errSheetRequired(sheets []string) *errs.Error {
	e := errs.New("validation.sheet_required", http.StatusUnprocessableEntity,
		"the workbook has more than one sheet; choose one with the sheet field")
	e.Details = map[string]any{"field": "sheet", "sheets": sheets}
	return e
}

// errSheetNotFound reports a worksheet name the workbook does not have. The
// details carry the available names, so a client can fix the request without
// downloading the file again.
func errSheetNotFound(sheet string, sheets []string) *errs.Error {
	e := errs.Invalid("the workbook has no sheet named " + sheet)
	e.Details = map[string]any{"field": "sheet", "sheets": sheets}
	return e
}

// errFileInvalid reports a file that cannot be read at all (no header row).
func errFileInvalid(message string) *errs.Error {
	return errs.Invalid(message)
}

// errRowInvalid reports a malformed data row. The row number is one-based and
// counts data rows only; the header is row zero.
func errRowInvalid(row int, reason string) *errs.Error {
	e := errs.Invalid("the file cannot be read")
	e.Details = map[string]any{"row": row, "reason": reason}
	return e
}

// errRowColumn reports one cell the file cannot express as a field value.
func errRowColumn(row int, column string, reason string) *errs.Error {
	e := errs.Invalid("row " + strconv.Itoa(row) + ": " + column + ": " + reason)
	e.Details = map[string]any{"row": row, "column": column, "reason": reason}
	return e
}

// errImportNotFound is the canonical 404 of the import detail endpoint: an
// unknown job, a foreign tenant job and a job of another type are
// indistinguishable from outside.
func errImportNotFound() *errs.Error {
	return errs.New("job.not_found", http.StatusNotFound, "import not found")
}

// errFileMissing reports a job whose staged upload disappeared. It is a server
// fault (the staging sweep or a lost disk), not a client mistake.
func errFileMissing() *errs.Error {
	return errs.New("internal.error", http.StatusInternalServerError, "the staged upload is no longer available")
}

// errStagedFileMissing refuses a retry of an import whose staged upload is gone.
// It is a 409, not a 500: the retry re-runs the same file_path, so the only way
// forward is to upload the file again, which the message says.
func errStagedFileMissing() *errs.Error {
	e := errs.New("job.not_retryable", http.StatusConflict,
		"the staged import file is no longer available; upload the file again")
	e.Details = map[string]any{"reason": "staged_file_missing"}
	return e
}

// sortedDiagnostics orders a field diagnostic list so an error response is
// byte-identical for the same request.
func sortedDiagnostics(items []map[string]any) []map[string]any {
	sort.Slice(items, func(i, j int) bool {
		left, _ := items[i]["field"].(string)
		right, _ := items[j]["field"].(string)
		if left != right {
			return left < right
		}
		leftReason, _ := items[i]["reason"].(string)
		rightReason, _ := items[j]["reason"].(string)
		return leftReason < rightReason
	})
	return items
}
