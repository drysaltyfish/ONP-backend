package errs_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

func TestWriteEnvelope(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(reqctx.WithRequestID(req.Context(), "req-1"))
	rec := httptest.NewRecorder()
	errs.Write(rec, req, errs.WithDetails(errs.New("perm.denied", http.StatusForbidden, "denied"), map[string]any{"x": 1}))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d", rec.Code)
	}
	var body struct {
		Error struct {
			Code      string         `json:"code"`
			Message   string         `json:"message"`
			RequestID string         `json:"request_id"`
			Details   map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "perm.denied" || body.Error.RequestID != "req-1" || body.Error.Details["x"] == nil {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

// A classified 500 keeps its cause. The write point is the only place the
// reason can reach the log, so an envelope that drops it makes every database
// failure undiagnosable.
func TestInternalKeepsCause(t *testing.T) {
	cause := errors.New("connection reset by peer")
	err := errs.Internal(fmt.Errorf("load table: %w", cause))
	if !errors.Is(err, cause) {
		t.Fatalf("errors.Is(%v, cause) = false, want the cause to stay reachable", err)
	}
	apiErr, ok := errs.As(err)
	if !ok {
		t.Fatalf("error = %v, want *errs.Error", err)
	}
	if apiErr.Code != "internal.error" || apiErr.Status != http.StatusInternalServerError {
		t.Fatalf("envelope = %q/%d, want internal.error/500", apiErr.Code, apiErr.Status)
	}
}

// A typed 500 is logged with its cause. Today only untyped errors reach the
// log, so a database failure leaves a bare "status=500" in the access log.
func TestLogWriteLogsTypedServerErrorWithCause(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	req := httptest.NewRequest(http.MethodGet, "/v1/tables", nil)
	rec := httptest.NewRecorder()

	errs.LogWrite(req.Context(), log, rec, req,
		errs.Internal(fmt.Errorf("list tables: %w", errors.New("connection reset by peer"))))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	logged := buf.String()
	if !strings.Contains(logged, "connection reset by peer") {
		t.Fatalf("log = %q, want the cause of the 500", logged)
	}
	if !strings.Contains(logged, "internal.error") {
		t.Fatalf("log = %q, want the error code", logged)
	}
}

// A business answer is not an incident: 4xx stay out of the error log.
func TestLogWriteLeavesClientErrorsOutOfTheLog(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	req := httptest.NewRequest(http.MethodGet, "/v1/tables/unknown", nil)
	rec := httptest.NewRecorder()

	errs.LogWrite(req.Context(), log, rec, req, errs.NotFound("table"))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if logged := buf.String(); logged != "" {
		t.Fatalf("log = %q, want nothing for a business answer", logged)
	}
}
