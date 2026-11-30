package identity_test

import (
	"context"
	"net/http"
	"testing"
)

func TestBootstrapCreatesPlatformAdminOnce(t *testing.T) {
	h := newHarness(t)
	token := h.bootstrapPlatformAdmin()

	if again, err := h.svc.Bootstrap(context.Background(), "root2", "root2@example.com", platformPassword); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	} else if again.Created {
		t.Fatal("second bootstrap created another administrator")
	}
	if n := h.countRows("SELECT count(*) FROM users WHERE 'platform_admin' = ANY(scopes)"); n != 1 {
		t.Fatalf("platform admins = %d, want 1", n)
	}

	me := h.get("/v1/auth/me", token)
	if me.status != http.StatusOK {
		t.Fatalf("me status = %d code = %s", me.status, me.code())
	}
	if me.body["tenant_id"] != nil {
		t.Fatalf("platform admin tenant_id = %v, want null", me.body["tenant_id"])
	}
	scopes, _ := me.body["scopes"].([]any)
	if len(scopes) != 1 || scopes[0] != "platform_admin" {
		t.Fatalf("scopes = %v", scopes)
	}
}

func TestBootstrapRejectsExistingIdentity(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	hash, err := h.svc.Hasher().Hash("another-secret-123")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	// A tenant user with the same username already exists, but no platform
	// administrator does.
	if _, err := h.pool.Exec(ctx, `INSERT INTO users
		(id, tenant_id, username, email, status, password_hash, scopes, auth_epoch, created_at, updated_at)
		VALUES ('01HTENANTUSER0000000000000', NULL, 'root', 'other@example.com', 'active', $1, '{}', 0, now(), now())`, hash); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := h.svc.Bootstrap(ctx, "root", "root@example.com", platformPassword); err == nil {
		t.Fatal("bootstrap must fail when the username already exists")
	}
	if n := h.countRows("SELECT count(*) FROM users"); n != 1 {
		t.Fatalf("users = %d, want 1 (no overwrite)", n)
	}
}
