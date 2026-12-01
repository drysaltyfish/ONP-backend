package configsvc_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// featureRoute serves the fake feature route through the production feature
// middleware with the tenant of the test. The production route table never
// contains this route, which is why it is not mounted on the stack server.
func featureRoute(t *testing.T, h *harness, feature string) apiResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/fake-feature", nil)
	ctx := reqctx.WithTenantID(req.Context(), h.tenant)
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	h.svc.RequireFeature(feature)(next).ServeHTTP(rec, req)
	out := apiResponse{status: rec.Code, header: rec.Header().Clone()}
	if raw := rec.Body.Bytes(); len(raw) > 0 {
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			out.body = decoded
		}
	}
	return out
}

// A feature switch wraps a fake route: disabled returns 501 with the feature
// name, enabled returns 200. The production route table never contains the
// fake route.
func TestFeatureMiddlewareOnFakeRoute(t *testing.T) {
	h := newHarness(t)

	prod := newAPIClient(t, h)
	res := prod.do(http.MethodGet, "/v1/fake-feature", nil, adminHeaders(h.tenant))
	if res.status != http.StatusNotFound {
		t.Fatalf("fake route exists in the production table: %d", res.status)
	}

	res = featureRoute(t, h, "workflow")
	if res.status != http.StatusNotImplemented || res.code() != "feature.disabled" {
		t.Fatalf("disabled feature = %d %s", res.status, res.code())
	}
	if res.details()["feature"] != "workflow" {
		t.Fatalf("details = %#v", res.details())
	}

	if err := h.svc.SetFeature(context.Background(), platformActor(), "workflow", true); err != nil {
		t.Fatalf("enable feature: %v", err)
	}
	res = featureRoute(t, h, "workflow")
	if res.status != http.StatusOK {
		t.Fatalf("enabled feature = %d %s", res.status, res.code())
	}
}

func TestUnregisteredFeatureFailsClosed(t *testing.T) {
	h := newHarness(t)
	res := featureRoute(t, h, "ghost")
	if res.status != http.StatusNotImplemented || res.code() != "feature.disabled" {
		t.Fatalf("unregistered feature = %d %s", res.status, res.code())
	}
}
