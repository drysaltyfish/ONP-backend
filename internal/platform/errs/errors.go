package errs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Error is a typed API error rendered through the single error envelope.
type Error struct {
	Code    string         `json:"code"`
	Status  int            `json:"-"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
	// Header carries response headers that belong to this error (for example
	// Retry-After). Write applies it before the status code is written.
	Header http.Header `json:"-"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// New builds an API error.
func New(code string, status int, message string) *Error {
	return &Error{Code: code, Status: status, Message: message}
}

func WithDetails(e *Error, details map[string]any) *Error {
	e.Details = details
	return e
}

func Invalid(message string) *Error {
	return New("validation.invalid", http.StatusUnprocessableEntity, message)
}

func FieldError(field, reason string) map[string]any {
	return map[string]any{"field": field, "reason": reason}
}

// Fields builds validation.invalid with a field list.
func Fields(message string, fields []map[string]any) *Error {
	return WithDetails(Invalid(message), map[string]any{"fields": fields})
}

func NotFound(resource string) *Error {
	return New("resource.not_found", http.StatusNotFound, resource+" not found")
}

func Forbidden(code, message string) *Error {
	return New(code, http.StatusForbidden, message)
}

func Unauthorized(code, message string) *Error {
	return New(code, http.StatusUnauthorized, message)
}

func Conflict(code, message string) *Error {
	return New(code, http.StatusConflict, message)
}

func Internal(err error) *Error {
	return New("internal.error", http.StatusInternalServerError, "internal server error")
}

// As extracts a typed error.
func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

type envelope struct {
	Error body `json:"error"`
}

type body struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	RequestID string         `json:"request_id"`
	Details   map[string]any `json:"details,omitempty"`
}

// Write renders err as the canonical error envelope.
func Write(w http.ResponseWriter, r *http.Request, err error) {
	e, ok := As(err)
	if !ok {
		e = Internal(err)
	}
	if e.Status == 0 {
		e.Status = http.StatusInternalServerError
	}
	status := e.Status
	if status < 400 || status > 599 {
		status = http.StatusInternalServerError
	}
	for key, values := range e.Header {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(envelope{Error: body{
		Code:      e.Code,
		Message:   e.Message,
		RequestID: reqctx.RequestID(r.Context()),
		Details:   e.Details,
	}})
}

// LogWrite writes an error and logs unexpected ones at error level.
func LogWrite(ctx context.Context, log *slog.Logger, w http.ResponseWriter, r *http.Request, err error) {
	if _, ok := As(err); !ok {
		log.ErrorContext(ctx, "unhandled request error", "error", err)
	}
	Write(w, r, err)
}
