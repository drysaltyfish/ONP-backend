package configsvc_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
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
	r := chi.NewRouter()
	r.Use(fakeAuthMiddleware)
	r.Use(limiter.Middleware())
	r.Get("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	r.Get("/v1/ping", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	ts := httptest.NewServer(r)
	defer ts.Close()

	for i := 0; i < 10; i++ {
		res, err := http.Get(ts.URL + "/healthz")
		if err != nil {
			t.Fatalf("healthz: %v", err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("healthz status = %d", res.StatusCode)
		}
	}

	call := func() *http.Response {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/ping", nil)
		req.Header.Set("X-Test-Tenant", h.tenant)
		req.Header.Set("X-Test-User", "user-a")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("ping: %v", err)
		}
		return res
	}
	for i := 0; i < 3; i++ {
		res := call()
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d", i, res.StatusCode)
		}
	}
	res := call()
	defer res.Body.Close()
	if res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", res.StatusCode)
	}
	if got := res.Header.Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	body, _ := io.ReadAll(res.Body)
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
	defer res2.Body.Close()
	if res2.StatusCode != http.StatusOK {
		t.Fatalf("after refill status = %d", res2.StatusCode)
	}
}

// fakeAuthMiddleware injects the identity that the real server middleware would
// have established from the bearer token.
func fakeAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if v := r.Header.Get("X-Test-Tenant"); v != "" {
			ctx = reqctx.WithTenantID(ctx, v)
		}
		if v := r.Header.Get("X-Test-User"); v != "" {
			ctx = reqctx.WithUserID(ctx, v)
		}
		if v := r.Header.Get("X-Test-Scopes"); v != "" {
			ctx = reqctx.WithScopes(ctx, strings.Split(v, ","))
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
