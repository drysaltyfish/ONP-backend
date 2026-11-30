package configsvc_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
)

// A feature switch wraps a fake route: disabled returns 501 with the feature
// name, enabled returns 200. The production route table never contains the
// fake route.
func TestFeatureMiddlewareOnFakeRoute(t *testing.T) {
	h := newHarness(t)

	prod := newAPIClient(t, h.svc, nil)
	res := prod.do(http.MethodGet, "/v1/fake-feature", nil, adminHeaders(h.tenant))
	if res.status != http.StatusNotFound {
		t.Fatalf("fake route exists in the production table: %d", res.status)
	}

	withFake := newAPIClient(t, h.svc, func(v1 chi.Router) {
		v1.With(h.svc.RequireFeature("workflow")).Get("/fake-feature", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})
	})

	res = withFake.do(http.MethodGet, "/v1/fake-feature", nil, adminHeaders(h.tenant))
	if res.status != http.StatusNotImplemented || res.code() != "feature.disabled" {
		t.Fatalf("disabled feature = %d %s", res.status, res.code())
	}
	if res.details()["feature"] != "workflow" {
		t.Fatalf("details = %#v", res.details())
	}

	if err := h.svc.SetFeature(context.Background(), platformActor(), "workflow", true); err != nil {
		t.Fatalf("enable feature: %v", err)
	}
	res = withFake.do(http.MethodGet, "/v1/fake-feature", nil, adminHeaders(h.tenant))
	if res.status != http.StatusOK {
		t.Fatalf("enabled feature = %d %s", res.status, res.code())
	}
}

func TestUnregisteredFeatureFailsClosed(t *testing.T) {
	h := newHarness(t)
	withFake := newAPIClient(t, h.svc, func(v1 chi.Router) {
		v1.With(h.svc.RequireFeature("ghost")).Get("/ghost", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
	})
	res := withFake.do(http.MethodGet, "/v1/ghost", nil, adminHeaders(h.tenant))
	if res.status != http.StatusNotImplemented || res.code() != "feature.disabled" {
		t.Fatalf("unregistered feature = %d %s", res.status, res.code())
	}
}
