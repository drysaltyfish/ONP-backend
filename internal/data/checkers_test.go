package data_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// TestCheckersRejectUnknownBindingResourceType pins the classification of an
// unsupported binding target: the resource type comes from the request, so an
// unknown one is a client error. errs.Internal would answer 500 for input the
// caller controls the moment a fourth binding level reaches this switch.
func TestCheckersRejectUnknownBindingResourceType(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	userID := h.user(tenantID, "alice")
	appID, _, _ := h.appTree(tenantID, userID, "Alpha")
	checkers := data.NewCheckers(h.pool)

	_, err := checkers.Exists(context.Background(), h.pool, tenantID, appID, "view", appID)
	if err == nil {
		t.Fatal("an unknown binding resource type was accepted")
	}
	apiErr, ok := errs.As(err)
	if !ok {
		t.Fatalf("error %v is not a typed API error", err)
	}
	if apiErr.Status != http.StatusUnprocessableEntity || apiErr.Code != "validation.unsupported_resource_type" {
		t.Fatalf("unknown resource type = %d %s, want 422 validation.unsupported_resource_type", apiErr.Status, apiErr.Code)
	}
	if got, _ := apiErr.Details["fields"].([]map[string]any); len(got) != 1 || got[0]["field"] != "resource_type" {
		t.Fatalf("details.fields = %v, want one field error naming resource_type", apiErr.Details)
	}
}
