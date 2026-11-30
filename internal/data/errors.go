package data

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// Typed errors of the data-model surface. Codes are fixed by the
// specification and by the ticket; handlers only render them.

func errNotFound(resource string) *errs.Error {
	return errs.New("resource.not_found", http.StatusNotFound, resource+" not found")
}

func errNameConflict(code, message string) *errs.Error {
	return errs.Conflict(code, message)
}

func errAppNameConflict() *errs.Error {
	return errNameConflict("app.name_conflict", "an app with this name already exists in the tenant")
}

func errTableNameConflict() *errs.Error {
	return errNameConflict("table.name_conflict", "a table with this name already exists in the app")
}

func errFieldNameConflict() *errs.Error {
	return errNameConflict("field.name_conflict", "a field with this name already exists in the table")
}

func errTypeMismatch(reason string) *errs.Error {
	return errs.Conflict("field.type_mismatch", reason)
}

func errIndexLocked(reason string) *errs.Error {
	return errs.Conflict("field.index_locked", reason)
}

func errReadOnlyField(reason string) *errs.Error {
	return errs.New("field.readonly", http.StatusUnprocessableEntity, reason)
}

// errValidation builds one 422 with per-attribute diagnostics.
func errValidation(message string, fields []map[string]any) *errs.Error {
	return errs.Fields(message, fields)
}

func fieldDiagnostic(field, reason string) map[string]any {
	return errs.FieldError(field, reason)
}

// errDuplicateValue reports a unique constraint violation with the field and
// the first conflicting record IDs.
func errDuplicateValue(fieldID string, recordIDs []string) *errs.Error {
	e := errs.Conflict("validation.duplicate_value", "the field already contains duplicate values")
	e.Details = map[string]any{"field": fieldID, "record_ids": recordIDs}
	return e
}

// errConversionFailed reports a type change whose existing values cannot be
// converted, with the first conflicting record IDs.
// errConversionRefused rejects a type change outside the whitelist, naming the
// source and target type.
func errConversionRefused(fieldID, from, to, reason string) *errs.Error {
	e := errTypeMismatch(reason)
	e.Details = map[string]any{"field": fieldID, "from_type": from, "to_type": to}
	return e
}

func errConversionFailed(fieldID, from, to string, recordIDs []string) *errs.Error {
	e := errTypeMismatch("existing values cannot be converted to the requested field type")
	e.Details = map[string]any{"field": fieldID, "from_type": from, "to_type": to, "record_ids": recordIDs}
	return e
}

// errScopeInsufficient rejects app creation from a caller without a tenant.
func errScopeInsufficient(message string) *errs.Error {
	return errs.Forbidden("scope.insufficient", message)
}

// errLimit builds a resource-shaped limit error (409) with current and limit.
func errLimit(code, resource string, current, limit int64) *errs.Error {
	e := errs.Conflict(code, code+" limit exceeded")
	e.Details = map[string]any{"resource": resource, "current": current, "limit": limit}
	return e
}

func errOptionLimit(current, limit int64) *errs.Error {
	e := errs.New("limit.option_count_exceeded", http.StatusUnprocessableEntity, "option count limit exceeded")
	e.Details = map[string]any{"resource": "limit.option_count", "current": current, "limit": limit}
	return e
}
