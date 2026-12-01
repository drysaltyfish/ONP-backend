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
	// cause is the failure this envelope classifies. It never reaches the
	// client; Unwrap exposes it so the write point can log why, and so
	// errors.Is/As still reach the original error.
	cause error
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Unwrap returns the classified cause (nil for business answers).
func (e *Error) Unwrap() error { return e.cause }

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

// The four server-fault constructors below produce the same envelope
// (internal.error/500) and differ only in where the failure came from: the
// source is the constructor's name, which is what the convention gate checks.
// All of them keep the cause, because a 500 without a reason cannot be
// diagnosed from the log (snapshot of the ticket-10 decision).
//
// Internal: a database or unexpected in-process failure.
// IO: a file or filesystem failure.
// Codec: an encode/decode failure.
// Port: a failure of a port (a cross-slice interface) call.
func Internal(err error) *Error { return serverFault(err) }

func IO(err error) *Error { return serverFault(err) }

func Codec(err error) *Error { return serverFault(err) }

func Port(err error) *Error { return serverFault(err) }

func serverFault(cause error) *Error {
	e := New("internal.error", http.StatusInternalServerError, "internal server error")
	e.cause = cause
	return e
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

// statusFor normalizes the status an envelope renders: an unset or
// out-of-range code is a server fault.
func statusFor(e *Error) int {
	status := e.Status
	if status < 400 || status > 599 {
		status = http.StatusInternalServerError
	}
	return status
}

// Write renders err as the canonical error envelope.
func Write(w http.ResponseWriter, r *http.Request, err error) {
	e, ok := As(err)
	if !ok {
		e = Internal(err)
	}
	status := statusFor(e)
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

// LogWrite writes an error and logs failures at error level: every untyped
// error, and every typed answer that renders as a 5xx (with its cause).
// Business answers (4xx) are not incidents and stay out of the log.
func LogWrite(ctx context.Context, log *slog.Logger, w http.ResponseWriter, r *http.Request, err error) {
	apiErr, typed := As(err)
	switch {
	case !typed:
		log.ErrorContext(ctx, "unhandled request error", "error", err)
	case statusFor(apiErr) >= http.StatusInternalServerError:
		attrs := []any{"code", apiErr.Code, "status", statusFor(apiErr)}
		if cause := errors.Unwrap(apiErr); cause != nil {
			attrs = append(attrs, "error", cause)
		}
		log.ErrorContext(ctx, "server error", attrs...)
	}
	Write(w, r, err)
}
