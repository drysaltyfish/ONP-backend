package configsvc_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

func TestTokenBucketTenantAndUserLayers(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{
		configsvc.KeyRateTenant: 5,
		configsvc.KeyRateUser:   2,
	})); err != nil {
		t.Fatalf("set rates: %v", err)
	}
	now := time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)
	limiter := configsvc.NewRateLimiter(h.svc.Limits(), func() time.Time { return now })

	for i := 0; i < 2; i++ {
		if err := limiter.Check(h.tenant, "user-a"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	err := limiter.Check(h.tenant, "user-a")
	e, ok := errs.As(err)
	if !ok || e.Status != 429 || e.Code != "limit.rate_exceeded" {
		t.Fatalf("user bucket error = %v", err)
	}
	if e.Details["bucket"] != "user" || e.Details["rate"] != 2 {
		t.Fatalf("user details = %#v", e.Details)
	}
	// Another user still has tokens; the tenant bucket is untouched by refill.
	if err := limiter.Check(h.tenant, "user-b"); err != nil {
		t.Fatalf("user-b: %v", err)
	}

	// One second later the user bucket is full again.
	now = now.Add(time.Second)
	if err := limiter.Check(h.tenant, "user-a"); err != nil {
		t.Fatalf("after refill: %v", err)
	}

	// Drain the tenant bucket: capacity 5, one token was taken above.
	now = now.Add(time.Second)
	limiter2 := configsvc.NewRateLimiter(h.svc.Limits(), func() time.Time { return now })
	for i := 0; i < 5; i++ {
		if err := limiter2.Check(h.tenant, "user-"+strconv.Itoa(i)); err != nil {
			t.Fatalf("tenant request %d: %v", i, err)
		}
	}
	err = limiter2.Check(h.tenant, "user-z")
	e, ok = errs.As(err)
	if !ok || e.Details["bucket"] != "tenant" {
		t.Fatalf("tenant bucket error = %v", err)
	}
	if retry, _ := e.Details["retry_after"].(int); retry < 1 {
		t.Fatalf("retry_after = %v", e.Details["retry_after"])
	}

	// Unauthenticated requests are not rate limited.
	if err := limiter2.Check("", ""); err != nil {
		t.Fatalf("anonymous: %v", err)
	}
}

func TestLoginLimiterUsesUsernameAndIP(t *testing.T) {
	h := newHarness(t)
	now := time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)
	limiter := configsvc.NewRateLimiter(h.svc.Limits(), func() time.Time { return now })
	rate := h.svc.Limits().RateUser("")
	for i := 0; i < rate; i++ {
		if err := limiter.AllowLogin("alice", "ip-1"); err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	if err := limiter.AllowLogin("alice", "ip-1"); err == nil {
		t.Fatal("login attempts were not limited")
	}
	// A different IP is a different bucket.
	if err := limiter.AllowLogin("alice", "ip-2"); err != nil {
		t.Fatalf("second ip: %v", err)
	}
}

// The middleware returns 429 with Retry-After and never counts health checks.
func TestRateLimitMiddleware(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.svc.SetTenant(ctx, tenantAdminActor(h.tenant), h.tenant, items(t, map[string]any{
		configsvc.KeyRateTenant: 3,
		configsvc.KeyRateUser:   3,
	})); err != nil {
		t.Fatalf("set rates: %v", err)
	}
	now := time.Date(2025, 3, 1, 9, 0, 0, 0, time.UTC)
	limiter := configsvc.NewRateLimiter(h.svc.Limits(), func() time.Time { return now })
	mw := limiter.Middleware()
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	serve := func(path, tenantID, userID string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		reqCtx := req.Context()
		if tenantID != "" {
			reqCtx = reqctx.WithTenantID(reqCtx, tenantID)
		}
		if userID != "" {
			reqCtx = reqctx.WithUserID(reqCtx, userID)
		}
		rec := httptest.NewRecorder()
		mw(ok).ServeHTTP(rec, req.WithContext(reqCtx))
		return rec
	}

	for i := 0; i < 10; i++ {
		res := serve("/healthz", "", "")
		if res.Code != http.StatusOK {
			t.Fatalf("healthz status = %d", res.Code)
		}
	}

	call := func() *httptest.ResponseRecorder { return serve("/v1/ping", h.tenant, "user-a") }
	for i := 0; i < 3; i++ {
		res := call()
		if res.Code != http.StatusOK {
			t.Fatalf("request %d status = %d", i, res.Code)
		}
	}
	res := call()
	if res.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", res.Code)
	}
	if got := res.Header().Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	body := res.Body.Bytes()
	var envelope struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if envelope.Error.Code != "limit.rate_exceeded" {
		t.Fatalf("code = %q", envelope.Error.Code)
	}
	if envelope.Error.Details["bucket"] != "tenant" {
		t.Fatalf("details = %#v", envelope.Error.Details)
	}

	// Refill restores the tenant bucket.
	now = now.Add(time.Second)
	res2 := call()
	if res2.Code != http.StatusOK {
		t.Fatalf("after refill status = %d", res2.Code)
	}
}
