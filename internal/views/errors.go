package views

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// Typed errors of the view surface. The codes are fixed by the ticket and the
// OpenAPI document; handlers only render them.

// errResourceNotFound is the canonical 404: a view of another tenant, a
// deleted view and a missing table are indistinguishable from outside.
func errResourceNotFound(resource string) *errs.Error {
	return errs.New("resource.not_found", http.StatusNotFound, resource+" not found")
}

// errViewTypeUnsupported refuses a type outside the product whitelist. The
// details carry the accepted types so a client does not have to guess.
func errViewTypeUnsupported(viewType string) *errs.Error {
	e := errs.New("validation.view_type_unsupported", http.StatusUnprocessableEntity,
		"the view type is not supported")
	supported := make([]string, 0, len(ViewTypes))
	for _, candidate := range ViewTypes {
		supported = append(supported, string(candidate))
	}
	e.Details = map[string]any{"type": viewType, "supported": supported}
	return e
}

// errVisibilityUnsupported refuses a create-time restricted visibility: the
// visibility of a view is set through the sharing endpoint, which validates the
// subject whitelist a restricted view requires.
func errVisibilityUnsupported(visibility string) *errs.Error {
	e := errs.New("validation.view_visibility_unsupported", http.StatusUnprocessableEntity,
		"create a public or personal view and set the restricted visibility through the sharing endpoint")
	e.Details = map[string]any{
		"visibility": visibility,
		"supported":  []string{string(VisibilityPublic), string(VisibilityPersonal)},
		"hint":       "PATCH /v1/views/{view_id}/sharing",
	}
	return e
}

// errViewForbidden refuses a restricted view to a caller it does not name. The
// caller may read views of the table, so existence is not the question here.
func errViewForbidden() *errs.Error {
	return errs.Forbidden("view.forbidden", "the view is not shared with the caller")
}

// errShareTokenInvalid refuses an unknown, revoked, expired or foreign share
// token. Every case answers the same, so the endpoint is not an oracle.
func errShareTokenInvalid() *errs.Error {
	return errs.Forbidden("view.share_token_invalid", "the share token is unknown, revoked or expired")
}

// errRestrictedSubjectsRequired refuses a restricted visibility without a
// subject: a restricted view nobody may see would be unreachable.
func errRestrictedSubjectsRequired() *errs.Error {
	return errValidation("a restricted view requires at least one subject",
		[]map[string]any{errFieldDiagnostic("subjects", "a restricted view requires at least one subject")})
}

// errLastView refuses to delete the last active view of a table.
func errLastView() *errs.Error {
	return errs.Conflict("view.last_view", "a table must keep at least one active view")
}

// errVersionConflict reports a stale optimistic lock.
func errVersionConflict(current, given int) *errs.Error {
	e := errs.Conflict("view.version_conflict", "the view was changed by someone else")
	e.Details = map[string]any{"current_version": current, "version": given}
	return e
}

// errNameConflict reports a duplicate active view name in the table.
func errNameConflict() *errs.Error {
	return errs.Conflict("view.name_conflict", "a view with this name already exists in the table")
}

// errValidation builds one 422 with per-attribute diagnostics.
func errValidation(message string, fields []map[string]any) *errs.Error {
	return errs.Fields(message, fields)
}

// errFieldDiagnostic names one configuration member in a validation failure.
func errFieldDiagnostic(member, reason string) map[string]any {
	return errs.FieldError(member, reason)
}

// asValidation translates a read-path authorization failure into the 422 the
// save path answers: at save time a field that is not an active field of the
// table is a configuration mistake, not an access decision.
func asValidation(err error, member string) error {
	typed, ok := errs.As(err)
	if !ok {
		return err
	}
	if typed.Status != http.StatusForbidden {
		return err
	}
	failed := errs.Fields(typed.Message, []map[string]any{errFieldDiagnostic(member, typed.Message)})
	return failed
}
