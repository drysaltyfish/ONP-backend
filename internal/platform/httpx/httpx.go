package httpx

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
)

// RequestID accepts a caller-provided ID or generates a ULID.
func RequestID(next http.Handler) http.Handler {
	gen := idgen.Or(nil)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get("X-Request-Id"))
		if id == "" || len(id) > 64 {
			id = gen.New()
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(reqctx.WithRequestID(r.Context(), id)))
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += n
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	return h.Hijack()
}

// AccessLog emits one structured line per request.
func AccessLog(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			sw := &statusWriter{ResponseWriter: w}
			next.ServeHTTP(sw, r)
			status := sw.status
			if status == 0 {
				status = http.StatusOK
			}
			log.InfoContext(r.Context(), "http_request",
				"request_id", reqctx.RequestID(r.Context()),
				"tenant_id", reqctx.TenantID(r.Context()),
				"user_id", reqctx.UserID(r.Context()),
				"method", r.Method,
				"path", r.URL.Path,
				"status", status,
				"duration_ms", time.Since(start).Milliseconds(),
				"bytes", sw.bytes,
			)
		})
	}
}

// Recover converts panics into a 500 envelope and alerts.
func Recover(log *slog.Logger, alert func(context.Context, string, string)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					log.ErrorContext(r.Context(), "panic recovered", "panic", rec, "request_id", reqctx.RequestID(r.Context()))
					if alert != nil {
						alert(r.Context(), "internal.error", "panic recovered")
					}
					errs.Write(w, r, errs.New("internal.error", http.StatusInternalServerError, "internal server error"))
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// Timeout limits handler execution. It is applied only to request/response
// routes; long-lived WebSocket routes are mounted outside it.
func Timeout(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || strings.HasPrefix(r.URL.Path, "/v1/collab") {
				next.ServeHTTP(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// bodyDefaults is the composition-wide request-body cap that routes without
// their own MaxBody inherit. Like the logger and the alert callback it is set
// once at composition time (server.New) and only read while serving.
var bodyDefaults struct {
	mu  sync.RWMutex
	max int64
}

// DefaultBodyLimit returns the cap a route without an explicit MaxBody
// inherits. An unset default is 1 MiB, the same value the server used before
// the cap became a per-route property.
func DefaultBodyLimit() int64 {
	bodyDefaults.mu.RLock()
	defer bodyDefaults.mu.RUnlock()
	if bodyDefaults.max <= 0 {
		return defaultMaxBodyBytes
	}
	return bodyDefaults.max
}

// SetDefaultBodyLimit sets the composition-wide request-body cap. It is safe to
// call concurrently with request handling.
func SetDefaultBodyLimit(n int64) {
	bodyDefaults.mu.Lock()
	defer bodyDefaults.mu.Unlock()
	bodyDefaults.max = n
}

// defaultMaxBodyBytes is the fallback cap when nothing set one; it is the
// historical 1 MiB of the /v1 router.
const defaultMaxBodyBytes = 1 << 20

// BodyLimit caps request bodies. A declared Content-Length over the cap is
// answered with the canonical 413 before the handler reads anything, so an
// oversized upload fails deterministically instead of at the first read; a
// chunked body is still bounded by MaxBytesReader while it is read.
func BodyLimit(n int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n > 0 && r.ContentLength > n {
				errs.Write(w, r, errs.New("request.too_large", http.StatusRequestEntityTooLarge, "request body too large"))
				return
			}
			if r.Body != nil && n > 0 {
				r.Body = http.MaxBytesReader(w, r.Body, n)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RequireJSON rejects non-JSON bodies on write methods.
func RequireJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch:
			ct := r.Header.Get("Content-Type")
			if ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
				errs.Write(w, r, errs.New("request.unsupported_media_type", http.StatusUnsupportedMediaType, "Content-Type must be application/json"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Decode reads a single JSON value and restores body semantics on error.
// Numbers are decoded as json.Number, so a decimal or a large integer reaches
// an any target exactly instead of being rounded through float64.
func Decode(w http.ResponseWriter, r *http.Request, dst any) error {
	err := decodeSingleJSON(r.Body, dst)
	if err == nil {
		return nil
	}
	if errors.Is(err, io.EOF) {
		return errs.Invalid("request body is required")
	}
	return decodeFailure(err)
}

// DecodeOptional reads a single JSON value exactly like Decode, except that an
// absent or empty body is a valid request instead of a 422. It is for handlers
// whose body is optional (logout): every other semantic — UseNumber, the
// single-value rule and the 413 mapping — is shared with Decode.
func DecodeOptional(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	err := decodeSingleJSON(r.Body, dst)
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	return decodeFailure(err)
}

// decodeSingleJSON is the shared decoder behind Decode and DecodeOptional. It
// returns io.EOF when the body is empty; the callers decide whether that is a
// failure. A trailing second value is already a typed client error here.
func decodeSingleJSON(body io.Reader, dst any) error {
	dec := json.NewDecoder(body)
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errs.New("request.too_large", http.StatusRequestEntityTooLarge, "request body too large")
		}
		return err
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		return errs.Invalid("request body must contain a single JSON value")
	}
	return nil
}

// decodeFailure maps a non-EOF decode error to the shared validation failure;
// an error that is already typed (the trailing-value failure) is preserved
// with its own message.
func decodeFailure(err error) error {
	if _, ok := errs.As(err); ok {
		return err
	}
	return errs.Invalid("invalid JSON body")
}

func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

// NotFound is the canonical 404.
func NotFound(w http.ResponseWriter, r *http.Request) {
	errs.Write(w, r, errs.New("resource.not_found", http.StatusNotFound, "resource not found"))
}

// MethodNotAllowed is the canonical 405.
func MethodNotAllowed(w http.ResponseWriter, r *http.Request) {
	errs.Write(w, r, errs.New("method.not_allowed", http.StatusMethodNotAllowed, "method not allowed"))
}

// PathParam returns the named chi route parameter of the request, or "" when
// the route does not declare it. Handlers use it instead of importing the
// router to read path values.
func PathParam(r *http.Request, name string) string {
	return chi.URLParam(r, name)
}

// ClientIP extracts a best-effort client IP.
func ClientIP(r *http.Request) string {
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		return strings.TrimSpace(strings.Split(v, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// HashIP returns a non-reversible digest for attempts/auditing.
func HashIP(ip string) string {
	sum := sha256.Sum256([]byte(ip))
	return hex.EncodeToString(sum[:16])
}

// AuditRequestID is a convenience for handlers emitting audit events.
func AuditRequestID(ctx context.Context) string { return reqctx.RequestID(ctx) }
