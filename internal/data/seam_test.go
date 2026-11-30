package data_test

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/identity"
)

// The data service fills /auth/me through the identity seam.
var _ identity.AppLister = (*data.Service)(nil)

func TestAppsForUserFillsTheIdentitySeam(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	bob := h.user(tenantID, "bob")
	appID := h.createApp(tenantID, alice, "Alpha")

	apps, err := h.svc.AppsForUser(h.as(tenantID, alice), tenantID, alice)
	if err != nil {
		t.Fatalf("apps for alice: %v", err)
	}
	if len(apps) != 1 {
		t.Fatalf("alice apps = %d, want 1", len(apps))
	}
	app, ok := apps[0].(data.App)
	if !ok || app.ID != appID {
		t.Fatalf("app payload = %#v", apps[0])
	}

	other, err := h.svc.AppsForUser(h.as(tenantID, bob), tenantID, bob)
	if err != nil {
		t.Fatalf("apps for bob: %v", err)
	}
	if len(other) != 0 {
		t.Fatalf("bob apps = %d, want 0", len(other))
	}
}
