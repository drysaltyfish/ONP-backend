package httpx_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

func TestEndpoint(t *testing.T) {
	var logs bytes.Buffer
	httpx.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { httpx.SetLogger(nil) })

	var alerts []string
	httpx.SetAlert(func(_ context.Context, source, summary string) {
		alerts = append(alerts, source+"|"+summary)
	})
	t.Cleanup(func() { httpx.SetAlert(nil) })

	locked := errs.New("auth.account_locked", http.StatusTooManyRequests, "account locked")
	locked.Header = http.Header{"Retry-After": {"30"}}

	cases := []struct {
		name       string
		fn         func(http.ResponseWriter, *http.Request) (httpx.Result, error)
		wantStatus int
		wantBody   []string
		notBody    []string
		wantHeader map[string]string
		wantAlerts int
		wantLog    bool
	}{
		{
			name: "renders status and body",
			fn: func(http.ResponseWriter, *http.Request) (httpx.Result, error) {
				return httpx.Result{Status: http.StatusCreated, Body: map[string]any{"id": "a1"}}, nil
			},
			wantStatus: http.StatusCreated,
			wantBody:   []string{`"id":"a1"`},
		},
		{
			name: "writes status only when Body is nil",
			fn: func(http.ResponseWriter, *http.Request) (httpx.Result, error) {
				return httpx.Result{Status: http.StatusNoContent}, nil
			},
			wantStatus: http.StatusNoContent,
		},
		{
			name: "renders typed error envelope",
			fn: func(http.ResponseWriter, *http.Request) (httpx.Result, error) {
				return httpx.Result{}, errs.New("validation.invalid", http.StatusUnprocessableEntity, "bad input")
			},
			wantStatus: http.StatusUnprocessableEntity,
			wantBody:   []string{`"code":"validation.invalid"`, `"message":"bad input"`, `"request_id":"req-7"`},
		},
		{
			name: "writes headers carried by the error",
			fn: func(http.ResponseWriter, *http.Request) (httpx.Result, error) {
				return httpx.Result{}, locked
			},
			wantStatus: http.StatusTooManyRequests,
			wantBody:   []string{`"code":"auth.account_locked"`},
			wantHeader: map[string]string{"Retry-After": "30"},
		},
		{
			name: "zero status is a programming error",
			fn: func(http.ResponseWriter, *http.Request) (httpx.Result, error) {
				return httpx.Result{Body: map[string]any{"leak": true}}, nil
			},
			wantStatus: http.StatusInternalServerError,
			wantBody:   []string{`"code":"internal.error"`},
			notBody:    []string{"leak"},
			wantAlerts: 1,
			wantLog:    true,
		},
		{
			name: "unexpected error is logged",
			fn: func(http.ResponseWriter, *http.Request) (httpx.Result, error) {
				return httpx.Result{}, errors.New("store unavailable")
			},
			wantStatus: http.StatusInternalServerError,
			wantBody:   []string{`"code":"internal.error"`, `"request_id":"req-7"`},
			wantLog:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			alerts = alerts[:0]

			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			req = req.WithContext(reqctx.WithRequestID(req.Context(), "req-7"))
			rec := httptest.NewRecorder()

			httpx.Endpoint(tc.fn).ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			body := rec.Body.String()
			if len(tc.wantBody) == 0 && body != "" {
				t.Fatalf("body = %q, want empty", body)
			}
			for _, want := range tc.wantBody {
				if !strings.Contains(body, want) {
					t.Fatalf("body = %q, want it to contain %q", body, want)
				}
			}
			for _, unwanted := range tc.notBody {
				if strings.Contains(body, unwanted) {
					t.Fatalf("body = %q, want it not to contain %q", body, unwanted)
				}
			}
			for key, want := range tc.wantHeader {
				if got := rec.Header().Get(key); got != want {
					t.Fatalf("header %s = %q, want %q", key, got, want)
				}
			}
			if len(alerts) != tc.wantAlerts {
				t.Fatalf("alerts = %v, want %d calls", alerts, tc.wantAlerts)
			}
			if tc.wantLog && !strings.Contains(logs.String(), "level=ERROR") {
				t.Fatalf("logs = %q, want an error line", logs.String())
			}
			if !tc.wantLog && logs.Len() != 0 {
				t.Fatalf("logs = %q, want no log output", logs.String())
			}
		})
	}
}

func TestEndpointAlertsWithSource(t *testing.T) {
	httpx.SetLogger(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	t.Cleanup(func() { httpx.SetLogger(nil) })

	var got []string
	httpx.SetAlert(func(_ context.Context, source, summary string) {
		got = append(got, source+"|"+summary)
	})
	t.Cleanup(func() { httpx.SetAlert(nil) })

	h := httpx.Endpoint(func(http.ResponseWriter, *http.Request) (httpx.Result, error) {
		return httpx.Result{}, nil
	})
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))

	if len(got) != 1 || !strings.HasPrefix(got[0], "internal.error|") {
		t.Fatalf("alert = %v, want one internal.error alert", got)
	}
}

func TestEndpointHooksAreConcurrencySafe(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	httpx.SetLogger(log)
	httpx.SetAlert(func(context.Context, string, string) {})
	t.Cleanup(func() {
		httpx.SetLogger(nil)
		httpx.SetAlert(nil)
	})

	h := httpx.Endpoint(func(http.ResponseWriter, *http.Request) (httpx.Result, error) {
		return httpx.Result{}, errs.New("validation.invalid", http.StatusUnprocessableEntity, "nope")
	})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			httpx.SetLogger(log)
			httpx.SetAlert(nil)
		}()
		go func() {
			defer wg.Done()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		}()
	}
	wg.Wait()
}

func TestEndpointNilBodyWritesStatusOnly(t *testing.T) {
	h := httpx.Endpoint(func(http.ResponseWriter, *http.Request) (httpx.Result, error) {
		return httpx.Result{Status: http.StatusNoContent}, nil
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "" {
		t.Fatalf("Content-Type = %q, want empty for nil body", ct)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("body = %q, want empty", rec.Body.String())
	}
}

func TestEndpointNilAlertHookIsSafe(t *testing.T) {
	httpx.SetAlert(nil)
	httpx.SetLogger(nil)
	h := httpx.Endpoint(func(http.ResponseWriter, *http.Request) (httpx.Result, error) {
		return httpx.Result{}, nil
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}
