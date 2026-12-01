package httpx

import (
	"context"
	"log/slog"
	"net/http"
	"sync"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Result is the value an Endpoint handler returns on success. Status is
// always explicit, including 200: a zero Status is a programming error, not a
// default. Body is encoded as JSON unless it is nil, in which case only the
// status code is written.
type Result struct {
	Status int
	Body   any
}

// adapterHooks holds the process-wide logger and alert callback used by the
// Endpoint adapter. The adapter signature carries neither, so they are set
// once at composition time (see server.New) and only read while serving.
var adapterHooks struct {
	mu    sync.RWMutex
	log   *slog.Logger
	alert func(context.Context, string, string)
}

// SetLogger sets the logger the Endpoint adapter uses for unexpected errors
// and programming errors. A nil logger restores slog.Default(). It is safe to
// call concurrently with request handling.
func SetLogger(log *slog.Logger) {
	adapterHooks.mu.Lock()
	defer adapterHooks.mu.Unlock()
	adapterHooks.log = log
}

// SetAlert sets the callback the Endpoint adapter invokes when a handler
// returns an invalid result. A nil callback disables alerting. It is safe to
// call concurrently with request handling.
func SetAlert(fn func(context.Context, string, string)) {
	adapterHooks.mu.Lock()
	defer adapterHooks.mu.Unlock()
	adapterHooks.alert = fn
}

func adapterLogger() *slog.Logger {
	adapterHooks.mu.RLock()
	defer adapterHooks.mu.RUnlock()
	if adapterHooks.log == nil {
		return slog.Default()
	}
	return adapterHooks.log
}

func adapterAlert(ctx context.Context, source, summary string) {
	adapterHooks.mu.RLock()
	fn := adapterHooks.alert
	adapterHooks.mu.RUnlock()
	if fn != nil {
		fn(ctx, source, summary)
	}
}

// Endpoint adapts a handler that returns a Result and an error into an
// http.HandlerFunc. Returned errors are rendered through the single error
// envelope by errs.LogWrite, which logs unexpected errors at error level. A
// zero Status is a programming error: it is logged, alerted once, and
// rendered as 500 internal.error instead of a zero status code.
func Endpoint(fn func(w http.ResponseWriter, r *http.Request) (Result, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		res, err := fn(w, r)
		if err != nil {
			errs.LogWrite(r.Context(), adapterLogger(), w, r, err)
			return
		}
		if res.Status == 0 {
			const summary = "handler returned no status"
			adapterLogger().ErrorContext(r.Context(), summary, "request_id", reqctx.RequestID(r.Context()))
			adapterAlert(r.Context(), "internal.error", summary)
			errs.Write(w, r, errs.New("internal.error", http.StatusInternalServerError, "internal server error"))
			return
		}
		if res.Body == nil {
			// A nil body writes the status only, matching the previous
			// httpx.NoContent behaviour (no Content-Type, empty body).
			w.WriteHeader(res.Status)
			return
		}
		JSON(w, res.Status, res.Body)
	}
}
