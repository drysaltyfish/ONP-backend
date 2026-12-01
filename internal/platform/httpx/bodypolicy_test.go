package httpx_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/go-chi/chi/v5"
)

// mountTable registers a table on a throwaway router. Mount is what publishes
// each route's body policy, so a request can be asked for its policy without
// travelling through the router.
func mountTable(routes httpx.Routes) {
	r := chi.NewRouter()
	r.Route(httpx.APIPrefix, func(v1 chi.Router) { routes.Mount(v1) })
}

// TestPolicyForReportsTheMountedRoutePolicy states the leaf of the interface:
// a middleware that has not reached the route yet can ask what the route
// allows, and the answer is the route's own declaration.
func TestPolicyForReportsTheMountedRoutePolicy(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) {}
	mountTable(httpx.Routes{
		httpx.Post("/json", h),
		{Method: http.MethodPatch, Path: "/capped", MaxBody: 4096, Handler: h},
		httpx.Post("/imports", h).Multipart(1 << 30),
		httpx.Get("/artifacts/{artifact_id}/content", h).Stream(),
	})
	for _, c := range []struct {
		name         string
		method, path string
		kind         httpx.BodyKind
		maxBody      int64
		bufferable   bool
	}{
		{"json default", http.MethodPost, "/v1/json", httpx.BodyJSON, 1 << 20, true},
		{"json route cap", http.MethodPatch, "/v1/capped", httpx.BodyJSON, 4096, true},
		{"multipart", http.MethodPost, "/v1/imports", httpx.BodyMultipart, 1 << 30, false},
		{"stream", http.MethodGet, "/v1/artifacts/a1/content", httpx.BodyStream, 0, false},
		{"method must match", http.MethodGet, "/v1/capped", httpx.BodyJSON, 1 << 20, true},
		{"unknown path", http.MethodPost, "/v1/nowhere", httpx.BodyJSON, 1 << 20, true},
	} {
		policy := httpx.PolicyFor(httptest.NewRequest(c.method, c.path, nil))
		if policy.Kind != c.kind || policy.MaxBody != c.maxBody {
			t.Errorf("%s: policy = {%d %d}, want {%d %d}", c.name, policy.Kind, policy.MaxBody, c.kind, c.maxBody)
		}
		if policy.Bufferable() != c.bufferable {
			t.Errorf("%s: Bufferable = %v, want %v", c.name, policy.Bufferable(), c.bufferable)
		}
	}
}

// TestPolicyForFallsBackToTheCompositionDefault keeps the composition default
// an explicit, per-request fact: it comes from the middleware server.New
// installs instead of a process-wide setter, and a route that declares its own
// cap ignores it.
func TestPolicyForFallsBackToTheCompositionDefault(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) {}
	mountTable(httpx.Routes{httpx.Post("/json", h)})
	probe := func(path string) httpx.BodyPolicy {
		var seen httpx.BodyPolicy
		handler := httpx.BodyDefault(512)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = httpx.PolicyFor(r)
		}))
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, path, nil))
		return seen
	}
	if got := probe("/v1/json"); got.MaxBody != 512 || got.Kind != httpx.BodyJSON {
		t.Fatalf("inherited policy = {%d %d}, want the composition default 512", got.Kind, got.MaxBody)
	}
}

// TestLimitedBodyCapsAtTheRoutePolicy is the reader the idempotency layer uses
// instead of touching r.Body: the cap comes from the route, and an overrun is
// the *http.MaxBytesError that every body gate already produces.
func TestLimitedBodyCapsAtTheRoutePolicy(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) {}
	mountTable(httpx.Routes{{Method: http.MethodPost, Path: "/capped", MaxBody: 8, Handler: h}})

	over := httptest.NewRequest(http.MethodPost, "/v1/capped", strings.NewReader("0123456789abcdef"))
	if _, err := io.ReadAll(httpx.LimitedBody(over)); err == nil {
		t.Fatal("a body over the route cap must stop the reader")
	} else if !strings.Contains(err.Error(), "too large") {
		t.Fatalf("over-cap error = %v, want the MaxBytesError of the body gate", err)
	}

	fits := httptest.NewRequest(http.MethodPost, "/v1/capped", strings.NewReader("01234567"))
	body, err := io.ReadAll(httpx.LimitedBody(fits))
	if err != nil || string(body) != "01234567" {
		t.Fatalf("body under the cap = %q, %v", body, err)
	}
}

// TestReadBodyMapsAnOverCapBodyTo413 pins the single 413 construction of the
// body policy: whichever layer reads a body, an overrun is the canonical
// request.too_large, not a bare io error.
func TestReadBodyMapsAnOverCapBodyTo413(t *testing.T) {
	h := func(http.ResponseWriter, *http.Request) {}
	mountTable(httpx.Routes{{Method: http.MethodPost, Path: "/capped", MaxBody: 8, Handler: h}})

	req := httptest.NewRequest(http.MethodPost, "/v1/capped", strings.NewReader("0123456789abcdef"))
	if _, err := httpx.ReadBody(req); err == nil {
		t.Fatal("a body over the route cap must fail")
	} else if typed, ok := errs.As(err); !ok || typed.Code != "request.too_large" || typed.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-cap error = %v, want 413 request.too_large", err)
	}

	declared := httptest.NewRequest(http.MethodPost, "/v1/capped", strings.NewReader("0123456789abcdef"))
	declared.ContentLength = 16 // the fast path: refused before any read
	if _, err := httpx.ReadBody(declared); err == nil {
		t.Fatal("a declared length over the cap must fail without reading")
	}

	fits := httptest.NewRequest(http.MethodPost, "/v1/capped", strings.NewReader("01234567"))
	body, err := httpx.ReadBody(fits)
	if err != nil || string(body) != "01234567" {
		t.Fatalf("body under the cap = %q, %v", body, err)
	}
}

// TestDecodeFrameSharesTheNumberSemanticsOfDecode is the collaboration half of
// the single decode entry point: a frame keeps a large integer exact, refuses
// a second value and refuses malformed JSON, exactly like a request body.
func TestDecodeFrameSharesTheNumberSemanticsOfDecode(t *testing.T) {
	var frame struct {
		Value any `json:"value"`
	}
	if err := httpx.DecodeFrame([]byte(`{"value":9007199254740993}`), &frame); err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	number, ok := frame.Value.(json.Number)
	if !ok || number.String() != "9007199254740993" {
		t.Fatalf("value = %#v, want the exact json.Number 9007199254740993", frame.Value)
	}
	if err := httpx.DecodeFrame([]byte(`{"value":1}{"value":2}`), &frame); err == nil {
		t.Fatal("a frame with two JSON values must be rejected")
	}
	if err := httpx.DecodeFrame([]byte(`{"value":`), &frame); err == nil {
		t.Fatal("a malformed frame must be rejected")
	}
}

var _ = errors.As
