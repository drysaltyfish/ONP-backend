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

// errViewTypeUnsupported refuses every type but grid in M1.
func errViewTypeUnsupported(viewType string) *errs.Error {
	e := errs.New("validation.view_type_unsupported", http.StatusUnprocessableEntity,
		"M1 only supports grid views")
	e.Details = map[string]any{"type": viewType, "supported": []string{string(TypeGrid)}}
	return e
}

// errVisibilityUnsupported refuses the restricted visibility in M1.
func errVisibilityUnsupported(visibility string) *errs.Error {
	e := errs.New("validation.view_visibility_unsupported", http.StatusUnprocessableEntity,
		"M1 only supports public and personal visibility")
	e.Details = map[string]any{
		"visibility": visibility,
		"supported":  []string{string(VisibilityPublic), string(VisibilityPersonal)},
	}
	return e
}

// errConfigUnsupported refuses a configuration section M1 does not store
// (grouping, form configuration and sharing subjects).
func errConfigUnsupported(section, reason string) *errs.Error {
	e := errs.New("validation.view_config_unsupported", http.StatusUnprocessableEntity, reason)
	e.Details = map[string]any{"section": section}
	return e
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
