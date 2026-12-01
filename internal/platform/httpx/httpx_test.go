package httpx_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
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
// PathParam reads a chi route parameter without letting a handler depend on
// the router package directly; a route that does not declare it yields "".
func TestPathParam(t *testing.T) {
	router := chi.NewRouter()
	var present, absent string
	router.Get("/apps/{app_id}", func(w http.ResponseWriter, r *http.Request) {
		present = httpx.PathParam(r, "app_id")
	})
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/apps/app_123", nil))
	if present != "app_123" {
		t.Fatalf("path param = %q, want app_123", present)
	}

	router.Get("/tables/{table_id}/views", func(w http.ResponseWriter, r *http.Request) {
		absent = httpx.PathParam(r, "app_id")
	})
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/tables/t1/views", nil))
	if absent != "" {
		t.Fatalf("absent path param = %q, want empty", absent)
	}

	if got := httpx.PathParam(httptest.NewRequest(http.MethodGet, "/apps/app_123", nil), "app_id"); got != "" {
		t.Fatalf("request outside a route = %q, want empty", got)
	}
}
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

// TestDecodeOptionalAcceptsAnEmptyBody pins the reason the optional entry
// exists: a handler whose body is optional (logout) must treat "no body" as a
// valid request, not as the validation failure Decode reports.
func TestDecodeOptionalAcceptsAnEmptyBody(t *testing.T) {
	for _, body := range []string{"", "  \n\t"} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		rec := httptest.NewRecorder()
		var dst struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := httpx.DecodeOptional(rec, req, &dst); err != nil {
			t.Fatalf("body %q: %v", body, err)
		}
	}
	// A request without a body reader at all is empty too.
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.Body = nil
	var dst struct{}
	if err := httpx.DecodeOptional(httptest.NewRecorder(), req, &dst); err != nil {
		t.Fatalf("nil body: %v", err)
	}
}

// TestDecodeOptionalKeepsDecodeSemantics: the optional entry differs from
// Decode only on an empty body. Exact numbers, the single-value rule and the
// 413 mapping stay shared.
func TestDecodeOptionalKeepsDecodeSemantics(t *testing.T) {
	rec := httptest.NewRecorder()

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"min":0.1234567890123456789}`))
	var numbers map[string]any
	if err := httpx.DecodeOptional(rec, req, &numbers); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if number, ok := numbers["min"].(json.Number); !ok || number.String() != "0.1234567890123456789" {
		t.Fatalf("decoded value = %#v, want the exact json.Number", numbers["min"])
	}

	req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1}{"b":2}`))
	var dst map[string]any
	err := httpx.DecodeOptional(rec, req, &dst)
	if err == nil {
		t.Fatal("trailing JSON must be rejected")
	}
	if e, ok := errs.As(err); !ok || e.Message != "request body must contain a single JSON value" {
		t.Fatalf("trailing error = %v", err)
	}

	req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":`))
	err = httpx.DecodeOptional(rec, req, &dst)
	if e, ok := errs.As(err); !ok || e.Code != "validation.invalid" {
		t.Fatalf("invalid JSON error = %v, want validation.invalid", err)
	}

	req = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"refresh_token":"a-long-token"}`))
	req.Body = http.MaxBytesReader(rec, req.Body, 4)
	err = httpx.DecodeOptional(rec, req, &dst)
	if e, ok := errs.As(err); !ok || e.Code != "request.too_large" || e.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized error = %v, want 413 request.too_large", err)
	}
}
