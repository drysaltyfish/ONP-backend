package httpx

import (
	"bufio"
	"bytes"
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
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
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
// routes; the collaboration WebSocket session outlives its request, so that
// one route is exempt. The exemption is decided by the route plus a real
// upgrade handshake, never by a client-supplied header: any other request,
// whatever it advertises, keeps its deadline.
func Timeout(d time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/collab" && websocket.IsWebSocketUpgrade(r) {
				next.ServeHTTP(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// BodyPolicy is the request-body framing of one route: which kind of body it
// carries and, for a route that reads one, the effective cap in bytes. Mount
// publishes each route's policy and PolicyFor reads it back, so a middleware
// that runs before the route chain asks what the route allows instead of
// guessing a composition default.
type BodyPolicy struct {
	// Kind is the framing the route declared.
	Kind BodyKind
	// MaxBody is the effective cap in bytes; 0 means the route reads no body.
	MaxBody int64
}

// Bufferable reports whether a middleware outside the route chain may read this
// body into memory under the cap. Only a JSON route may be buffered: an upload
// stays streaming and a stream route reads no body at all.
func (p BodyPolicy) Bufferable() bool { return p.Kind == BodyJSON }

// defaultMaxBodyBytes is the cap a route without MaxBody inherits when the
// composition root published none; it is the historical 1 MiB of the /v1
// router.
const defaultMaxBodyBytes = 1 << 20

// bodyDefaultKey carries the composition-wide body cap on the request context.
type bodyDefaultKey struct{}

// BodyDefault publishes the composition-wide request-body cap on the request.
// It replaces the process-wide setter the body policy used to read: the value
// belongs to the composed middleware chain (server.New installs it on /v1), it
// is published per request, and a route that declares MaxBody ignores it. It
// must sit before any middleware that reads a body.
func BodyDefault(maxBody int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), bodyDefaultKey{}, maxBody)))
		})
	}
}

// compositionBodyLimit returns the cap a route without MaxBody inherits from
// this request: the value or BodyDefault published, else the historical
// default.
func compositionBodyLimit(r *http.Request) int64 {
	if r != nil {
		if n, ok := r.Context().Value(bodyDefaultKey{}).(int64); ok && n > 0 {
			return n
		}
	}
	return defaultMaxBodyBytes
}

// PolicyFor returns the body policy of the route this request is matched to.
// The registry is filled by Mount. A request that matches no mounted route (an
// unknown path, or a unit test driving one middleware directly) gets the JSON
// kind with the composition default, so a body read outside a route chain is
// still bounded.
func PolicyFor(r *http.Request) BodyPolicy {
	policy, ok := lookupPolicy(r.Method, r.URL.Path)
	if !ok {
		policy = BodyPolicy{Kind: BodyJSON}
	}
	if policy.Kind != BodyStream && policy.MaxBody <= 0 {
		policy.MaxBody = compositionBodyLimit(r)
	}
	return policy
}

// LimitedBody returns the request body capped at the route's policy. It is how
// a middleware outside the route chain reads a body: the cap the route declared
// applies before the bytes reach memory, and an overrun surfaces as the same
// *http.MaxBytesError the route's own gate produces. A route that reads no body
// is returned unchanged.
func LimitedBody(r *http.Request) io.ReadCloser {
	if r.Body == nil {
		return http.NoBody
	}
	policy := PolicyFor(r)
	if policy.MaxBody <= 0 {
		return r.Body
	}
	return http.MaxBytesReader(nil, r.Body, policy.MaxBody)
}

// ReadBody reads the whole request body under the route's policy and returns
// it, leaving r.Body for the caller to restore (io.NopCloser over the returned
// bytes) when the handler still has to read it. A declared Content-Length over
// the cap is refused before any read and an overrun while reading is the
// canonical 413, so every layer that reads a body answers the same way.
func ReadBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	policy := PolicyFor(r)
	if policy.MaxBody > 0 && r.ContentLength > policy.MaxBody {
		return nil, tooLarge()
	}
	body, err := io.ReadAll(LimitedBody(r))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, tooLarge()
		}
		return nil, errs.Invalid("unable to read request body")
	}
	return body, nil
}

// tooLarge is the single 413 construction of the body policy: the route gate,
// the decoder and every middleware read render the same error.
func tooLarge() error {
	return errs.New("request.too_large", http.StatusRequestEntityTooLarge, "request body too large")
}

// limitBody is the one body gate. A declared Content-Length over the cap is
// answered with the canonical 413 before anything is read, so an oversized body
// fails deterministically instead of at the first read; a chunked body is still
// bounded by MaxBytesReader while it is read.
func limitBody(w http.ResponseWriter, r *http.Request, n int64, next http.Handler) {
	if n > 0 && r.ContentLength > n {
		errs.Write(w, r, tooLarge())
		return
	}
	if r.Body != nil && n > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, n)
	}
	next.ServeHTTP(w, r)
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

// DecodeFrame decodes one JSON text message with the same number semantics as
// Decode: UseNumber and exactly one value. A collaboration frame is not a
// request body, so the body cap and its 413 do not apply here; the frame's size
// is bounded by the channel's message limit instead.
func DecodeFrame(data []byte, dst any) error {
	dec := newJSONDecoder(bytes.NewReader(data))
	if err := dec.Decode(dst); err != nil {
		return errs.Invalid("frame must be a single JSON object")
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		return errs.Invalid("frame must contain a single JSON value")
	}
	return nil
}

// newJSONDecoder is the one decoder configuration of the package: every JSON
// entry point (body or frame) decodes numbers as json.Number.
func newJSONDecoder(reader io.Reader) *json.Decoder {
	dec := json.NewDecoder(reader)
	dec.UseNumber()
	return dec
}

// decodeSingleJSON is the shared decoder behind Decode and DecodeOptional. It
// returns io.EOF when the body is empty; the callers decide whether that is a
// failure. A trailing second value is already a typed client error here.
func decodeSingleJSON(body io.Reader, dst any) error {
	dec := newJSONDecoder(body)
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return tooLarge()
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
