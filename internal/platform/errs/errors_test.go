package errs_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
