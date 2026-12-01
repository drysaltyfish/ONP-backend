package notifications

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// Typed errors of the notification surface. The codes are fixed by the
// specification: the inbox reuses the generic not-found code so a foreign or
// missing id is indistinguishable from outside.

// errNotificationNotFound is the canonical 404: a notification of another user,
// of another tenant and a missing one are the same answer.
func errNotificationNotFound() *errs.Error {
	return errs.New("resource.not_found", http.StatusNotFound, "resource not found")
}

// errIDsRequired refuses an empty read request: the endpoint marks a named set
// of notifications, and an empty set would silently do nothing.
func errIDsRequired() *errs.Error {
	reason := "ids must name at least one notification"
	e := errs.New("validation.invalid", http.StatusUnprocessableEntity, reason)
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError("ids", reason)}}
	return e
}
