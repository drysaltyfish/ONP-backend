package comments

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

// Typed errors of the comment surface. The codes are fixed by the ticket and
// the OpenAPI document; handlers only render them.

// errCommentNotFound is the canonical 404 of the surface: a comment of another
// tenant, a soft-deleted comment and a comment on a record the caller may not
// read are indistinguishable from outside.
func errCommentNotFound() *errs.Error {
	return errs.New("comment.not_found", http.StatusNotFound, "comment not found")
}

// errLimitExceeded refuses the comment that would cross the per-record cap.
// current is the count the request would produce, so the client sees how far
// over the cap it is.
func errLimitExceeded(current int) *errs.Error {
	e := errs.Conflict("limit.comment_count_exceeded", "a record holds at most 1000 comments")
	e.Details = map[string]any{"current": current, "limit": MaxPerRecord}
	return e
}

// errNotAllowed refuses an edit or delete by a caller that is neither the
// author nor a holder of comment:manage.
func errNotAllowed() *errs.Error {
	return errs.Forbidden(policy.CodePermDenied, "only the author or a comment manager may change this comment")
}

// errFieldDiagnostic names one request member in a validation failure.
func errFieldDiagnostic(member, reason string) map[string]any {
	return errs.FieldError(member, reason)
}

// errValidation builds one 422 with per-member diagnostics.
func errValidation(message string, fields []map[string]any) *errs.Error {
	return errs.Fields(message, fields)
}

// errParentRecord refuses a reply whose parent belongs to another record: a
// thread never spans records.
func errParentRecord() *errs.Error {
	reason := "the parent comment belongs to another record"
	return errValidation(reason, []map[string]any{errFieldDiagnostic("parent_id", reason)})
}

// errParentUnknown refuses a reply whose parent does not exist in the tenant,
// was deleted or is not a comment at all.
func errParentUnknown() *errs.Error {
	reason := "the parent comment does not exist"
	return errValidation(reason, []map[string]any{errFieldDiagnostic("parent_id", reason)})
}

// errFieldUnknown refuses a cell comment on a field that is not an active
// field of the record's table.
func errFieldUnknown(fieldID string) *errs.Error {
	reason := "the field is not an active field of this table"
	e := errValidation(reason, []map[string]any{errFieldDiagnostic("field_id", reason)})
	e.Details["field_id"] = fieldID
	return e
}
