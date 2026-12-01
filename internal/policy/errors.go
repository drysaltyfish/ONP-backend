package policy

import (
	"net/http"
	"sort"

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

func errUnsupportedResourceType(rt string) *errs.Error {
	e := errs.New("validation.unsupported_resource_type", http.StatusUnprocessableEntity,
		"role bindings only support app, table and view resources")
	e.Details = map[string]any{"fields": []map[string]any{
		errs.FieldError("resource_type", "unsupported resource type: "+rt),
	}}
	return e
}

// errViewBindingScope refuses a scoped role on a view binding: row and field
// restrictions belong to the table level and a view binding must never carry
// them.
func errViewBindingScope() *errs.Error {
	e := errs.New("validation.permission_scope", http.StatusUnprocessableEntity,
		"a view binding cannot carry a row predicate or field permissions")
	e.Details = map[string]any{"fields": []map[string]any{
		errs.FieldError("resource_type", "view bindings only accept view actions"),
	}}
	return e
}

// errViewBindingPermissions refuses a role that declares a family other than
// view on a view binding.
func errViewBindingPermissions(family string) *errs.Error {
	e := errs.New("validation.permission_scope", http.StatusUnprocessableEntity,
		"a view binding only grants view:read and view:manage")
	e.Details = map[string]any{"fields": []map[string]any{
		errs.FieldError("role_id", "the role also declares "+family+" permissions"),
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

// FieldForbidden is the single origin of the field-level rejection: the caller
// may not read or write the named fields. The code is fixed by the
// specification; every slice asks policy for the envelope and passes only data.
func FieldForbidden(fields []string) *errs.Error {
	ids := append([]string(nil), fields...)
	sort.Strings(ids)
	e := errs.Forbidden(CodeFieldForbidden, "the caller may not access these fields")
	e.Details = map[string]any{"fields": ids}
	return e
}

// RowForbidden is the single origin of the row-level rejection: the record is
// outside the caller's writable row scope.
func RowForbidden() *errs.Error {
	return errs.Forbidden(CodeRowForbidden, "the record is outside the writable row scope")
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
