package app_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/app"
	"github.com/bitnp/onp-backend/internal/platform/config"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// TestStackServesTheProductionChain pins the refactor's structural claim: the
// test stack serves the handler that app.Serve builds, so a middleware change
// in production reaches the tests without a second copy. The probes cross the
// chain (request id, recover/access log, timeout, auth, route table and the
// not-found/method-not-allowed handlers) and compare the two surfaces request
// by request.
func TestStackServesTheProductionChain(t *testing.T) {
	stack := testutil.NewStack(t)
	prod := httptest.NewServer(app.Serve(
		stack.Runtime,
		config.Config{RequestTimeout: 30 * time.Second, MaxBodyBytes: 1 << 20},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		stack.Runtime.Authenticator,
	).Handler)
	defer prod.Close()

	cases := []struct{ method, path string }{
		{http.MethodGet, "/healthz"},
		{http.MethodGet, "/readyz"},
		{http.MethodGet, "/no-such-route"},
		{http.MethodPost, "/healthz"},
		{http.MethodGet, "/v1/no-such-route"},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			want := probe(t, stack.Server.URL, c.method, c.path)
			got := probe(t, prod.URL, c.method, c.path)
			if got.status != want.status {
				t.Fatalf("status = %d, want the production status %d", got.status, want.status)
			}
			if got.code != want.code {
				t.Fatalf("error code = %q, want the production code %q", got.code, want.code)
			}
			if got.requestID == "" || want.requestID == "" {
				t.Fatalf("request id = (stack %q, production %q), want both from the request-id middleware", want.requestID, got.requestID)
			}
			if got.contentType != want.contentType {
				t.Fatalf("content type = %q, want the production type %q", got.contentType, want.contentType)
			}
		})
	}
}

// TestStackOnlyDiffersByTheTestCredentialBridge records the one remaining
// difference between the two surfaces: the X-Test-* headers authenticate on
// the stack and nowhere else. The bridge decorates the handler produced by
// app.Serve; it is not a second middleware chain.
func TestStackOnlyDiffersByTheTestCredentialBridge(t *testing.T) {
	stack := testutil.NewStack(t)
	prod := httptest.NewServer(app.Serve(
		stack.Runtime,
		config.Config{RequestTimeout: 30 * time.Second, MaxBodyBytes: 1 << 20},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		stack.Runtime.Authenticator,
	).Handler)
	defer prod.Close()

	headers := map[string]string{testutil.HeaderTenant: "tenant-1", testutil.HeaderUser: "user-1"}
	if got := probeWithHeaders(t, stack.Server.URL, headers).status; got != http.StatusNotFound {
		t.Fatalf("stack request with X-Test headers = %d, want 404 after the bridge authenticated it", got)
	}
	if got := probeWithHeaders(t, prod.URL, headers).status; got != http.StatusUnauthorized {
		t.Fatalf("production request with X-Test headers = %d, want 401 (the bridge is test-only)", got)
	}
}

type probeResult struct {
	status      int
	code        string
	requestID   string
	contentType string
}

func probe(t *testing.T, base, method, path string) probeResult {
	t.Helper()
	return probeWithHeaders(t, base, nil, method, path)
}

func probeWithHeaders(t *testing.T, base string, headers map[string]string, methodPath ...string) probeResult {
	t.Helper()
	method, path := http.MethodGet, "/v1/no-such-route"
	if len(methodPath) == 2 {
		method, path = methodPath[0], methodPath[1]
	}
	req, err := http.NewRequest(method, base+path, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	out := probeResult{
		status:      res.StatusCode,
		requestID:   res.Header.Get("X-Request-Id"),
		contentType: res.Header.Get("Content-Type"),
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		out.code = envelope.Error.Code
	}
	return out
}
