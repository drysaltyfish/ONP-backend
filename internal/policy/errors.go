package policy

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// Typed errors of the authorization surface. Codes are fixed by the
// specification; handlers only render them through the single envelope.

func fieldError(field, reason string) *errs.Error {
	return errs.Fields(reason, []map[string]any{errs.FieldError(field, reason)})
}

func errRoleNameConflict() *errs.Error {
	return errs.Conflict("role.name_conflict", "role name already exists in this app")
}

func errRoleBound() *errs.Error {
	return errs.Conflict("role.bound", "role is still bound to a principal; unbind it first")
}

func errRoleSystem() *errs.Error {
	return errs.Conflict("role.system", "system roles cannot be renamed or deleted")
}

func errGroupBound() *errs.Error {
	return errs.Conflict("group.bound", "group is still bound to a role; unbind it first")
}

func errNotFound(resource string) *errs.Error {
	return errs.New("resource.not_found", http.StatusNotFound, resource+" not found")
}

func errUnsupportedResourceType(rt string) *errs.Error {
	e := errs.New("validation.unsupported_resource_type", http.StatusUnprocessableEntity,
		"role bindings only support app and table resources")
	e.Details = map[string]any{"fields": []map[string]any{
		errs.FieldError("resource_type", "unsupported resource type: "+rt),
	}}
	return e
}

func errPermissionScope() *errs.Error {
	e := errs.New("validation.permission_scope", http.StatusUnprocessableEntity,
		"a role carrying a row predicate or field permissions can only be bound to a table")
	e.Details = map[string]any{"fields": []map[string]any{
		errs.FieldError("resource_type", "scoped roles must be bound to a table"),
	}}
	return e
}

// ErrorFor converts a denied decision into the envelope error. Allowed
// decisions return nil.
func ErrorFor(d Decision) error {
	if d.Allowed {
		return nil
	}
	code := d.Code
	if code == "" {
		code = CodePermDenied
	}
	message := d.Reason
	if message == "" {
		message = "permission denied"
	}
	return errs.Forbidden(code, message)
}
