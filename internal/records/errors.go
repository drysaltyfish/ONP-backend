package records

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// Typed errors of the record write path. Codes are fixed by the specification
// and by ticket 07; handlers only render them.

func errNotFound(resource string) *errs.Error {
	return errs.New("resource.not_found", http.StatusNotFound, resource+" not found")
}

// errValidation builds one 422 with per-field diagnostics.
func errValidation(message string, fields []map[string]any) *errs.Error {
	return errs.Fields(message, fields)
}

// fieldDiagnostic is one entry of details.fields[].
func fieldDiagnostic(field, reason string) map[string]any {
	return errs.FieldError(field, reason)
}

// errReadOnlyField rejects a client write to a server-assigned field
// (created/updated time and by, auto number).
func errReadOnlyField(fields []string) *errs.Error {
	e := errs.New("field.readonly", http.StatusUnprocessableEntity, "server-assigned fields are read-only")
	e.Details = map[string]any{"fields": fields}
	return e
}

// errFieldForbidden rejects a write to a field the caller may not write.
func errFieldForbidden(fields []string) *errs.Error {
	e := errs.Forbidden("field.forbidden", "the caller may not write these fields")
	e.Details = map[string]any{"fields": fields}
	return e
}

// errRowForbidden rejects a write that lands outside the writable row scope.
func errRowForbidden() *errs.Error {
	return errs.Forbidden("perm.row_forbidden", "the record is outside the writable row scope")
}

// errVersionConflict reports an optimistic-lock mismatch together with the
// current version and a summary of the current values.
func errVersionConflict(expected, current int64, summary map[string]any) *errs.Error {
	e := errs.Conflict("record.version_conflict", "the record version does not match")
	e.Details = map[string]any{"version": expected, "current_version": current, "current": summary}
	return e
}

// errDuplicateValue reports a unique-constraint violation of one field.
func errDuplicateValue(fieldID, recordID string) *errs.Error {
	e := errs.Conflict("validation.duplicate_value", "the field already contains this value")
	e.Details = map[string]any{"field": fieldID}
	if recordID != "" {
		e.Details["record_ids"] = []string{recordID}
	}
	return e
}

// errRecordLimit reports the record-count limit of the tenant.
func errRecordLimit(current, limit int64) *errs.Error {
	e := errs.Conflict("limit.record_count_exceeded", "record count limit exceeded")
	e.Details = map[string]any{"resource": "limit.record_count", "current": current, "limit": limit}
	return e
}

// errTableBusy reports a bulk write that could not take the table row lock in
// time. Another write of the same table holds it until it commits, so the
// answer is a conflict the caller can retry; the refused write left nothing
// behind.
func errTableBusy() *errs.Error {
	return errs.Conflict("records.table_busy", "the table is being written by another request; retry later")
}

// errBatchSize reports a batch larger than limit.batch_size.
func errBatchSize(current, limit int64) *errs.Error {
	e := errs.New("limit.batch_size_exceeded", http.StatusUnprocessableEntity, "batch size limit exceeded")
	e.Details = map[string]any{"resource": "limit.batch_size", "current": current, "limit": limit}
	return e
}

// errBatchItem wraps a per-record failure with the index that failed. The
// whole batch is rolled back, so index points at the first rejected item.
func errBatchItem(index int, cause error) *errs.Error {
	code, status, message, details := "validation.invalid", http.StatusUnprocessableEntity, "batch item rejected", map[string]any{}
	if typed, ok := errs.As(cause); ok {
		code, status, message = typed.Code, typed.Status, typed.Message
		for key, value := range typed.Details {
			details[key] = value
		}
	}
	errors := []map[string]any{{
		"code":    code,
		"message": message,
		"details": details,
	}}
	out := errs.New(code, status, message)
	out.Details = map[string]any{"index": index, "errors": errors}
	return out
}
