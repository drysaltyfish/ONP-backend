package httpx_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

func TestRequestIDHonorsHeader(t *testing.T) {
	h := httpx.RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reqctx.RequestID(r.Context()) != "given" {
			t.Fatalf("request id = %q", reqctx.RequestID(r.Context()))
		}
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Request-Id", "given")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Header().Get("X-Request-Id") != "given" {
		t.Fatalf("response id = %q", rec.Header().Get("X-Request-Id"))
	}
}

func TestRecoverWrites500(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := httpx.Recover(log, nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "internal.error") {
		t.Fatalf("body = %s", rec.Body.String())
	}
}

// A decimal that float64 cannot represent must reach the caller as its exact
// JSON literal: handlers decode into map[string]any and store the text.
func TestDecodeKeepsExactNumbers(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"min":0.1234567890123456789}`))
	rec := httptest.NewRecorder()
	var dst map[string]any
	if err := httpx.Decode(rec, req, &dst); err != nil {
		t.Fatalf("decode: %v", err)
	}
	number, ok := dst["min"].(json.Number)
	if !ok {
		t.Fatalf("decoded value type = %T, want json.Number", dst["min"])
	}
	if number.String() != "0.1234567890123456789" {
		t.Fatalf("number = %s", number.String())
	}
}

func TestDecodeRejectsTrailingJSON(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}{"b":2}`))
	rec := httptest.NewRecorder()
	var dst map[string]any
	if err := httpx.Decode(rec, req, &dst); err == nil {
		t.Fatal("expected error")
	}
}
