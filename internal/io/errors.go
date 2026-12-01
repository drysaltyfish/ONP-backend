package io

import (
	"net/http"
	"sort"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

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
