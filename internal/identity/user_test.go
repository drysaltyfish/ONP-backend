package identity_test

import (
	"net/http"
	"testing"
)

func TestCreateUserConflictsAndValidation(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	tenantID, admin := h.tenantFixture(platform, "acme")

	res := h.createUser(admin, "alice", "alice@example.com", userPassword, nil)
	if res.status != http.StatusCreated {
		t.Fatalf("create user = %d code = %s body = %v", res.status, res.code(), res.body)
	}
	if res.str("tenant_id") != tenantID {
		t.Fatalf("user tenant_id = %q, want %q", res.str("tenant_id"), tenantID)
	}
	if res.str("status") != "active" {
		t.Fatalf("user status = %q", res.str("status"))
	}
	scopes, _ := res.body["scopes"].([]any)
	if len(scopes) != 1 || scopes[0] != "member" {
		t.Fatalf("user scopes = %v", scopes)
	}
	if _, leaked := res.body["password_hash"]; leaked {
		t.Fatal("user response must not expose password_hash")
	}
	if v, ok := res.body["external_id"]; !ok || v != nil {
		t.Fatalf("external_id = %v, want null", res.body["external_id"])
	}

	sameEmail := h.createUser(admin, "alice2", "ALICE@example.com", userPassword, nil)
	if sameEmail.status != http.StatusConflict || sameEmail.code() != "user.email_conflict" {
		t.Fatalf("duplicate email = %d code = %s", sameEmail.status, sameEmail.code())
	}
	sameName := h.createUser(admin, "ALICE", "alice2@example.com", userPassword, nil)
	if sameName.status != http.StatusConflict || sameName.code() != "user.username_conflict" {
		t.Fatalf("duplicate username = %d code = %s", sameName.status, sameName.code())
	}
	shortPassword := h.createUser(admin, "bob", "bob@example.com", "short", nil)
	if shortPassword.status != http.StatusUnprocessableEntity || shortPassword.code() != "validation.invalid" {
		t.Fatalf("short password = %d code = %s", shortPassword.status, shortPassword.code())
	}
	if n := h.countRows("SELECT count(*) FROM users WHERE tenant_id=$1", tenantID); n != 2 {
		t.Fatalf("tenant users = %d, want 2", n)
	}
}

func TestCreateUserRequiresTenantAdmin(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	if res := h.createUser(admin, "member", "member@example.com", userPassword, nil); res.status != http.StatusCreated {
		t.Fatalf("create member = %d code = %s", res.status, res.code())
	}
	member := h.login("member", userPassword)

	if got := h.createUser(member, "other", "other@example.com", userPassword, nil); got.status != http.StatusForbidden || got.code() != "scope.insufficient" {
		t.Fatalf("member create user = %d code = %s", got.status, got.code())
	}
	if got := h.get("/v1/users", member); got.status != http.StatusForbidden || got.code() != "scope.insufficient" {
		t.Fatalf("member list users = %d code = %s", got.status, got.code())
	}
	// A platform administrator has no tenant and therefore no user-management
	// scope inside a tenant.
	if got := h.post("/v1/users", map[string]any{
		"username": "x", "email": "x@example.com", "password": userPassword,
	}, platform); got.status != http.StatusForbidden || got.code() != "scope.insufficient" {
		t.Fatalf("platform create user = %d code = %s", got.status, got.code())
	}
}

func TestDisableUserInvalidatesIssuedAccessToken(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	userID := h.createUser(admin, "alice", "alice@example.com", userPassword, nil).str("id")
	alice := h.login("alice", userPassword)

	if got := h.get("/v1/auth/me", alice); got.status != http.StatusOK {
		t.Fatalf("me before disable = %d code = %s", got.status, got.code())
	}
	res := h.patch("/v1/users/"+userID, map[string]any{"status": "disabled"}, admin)
	if res.status != http.StatusOK || res.str("status") != "disabled" {
		t.Fatalf("disable user = %d body = %v", res.status, res.body)
	}
	if got := h.get("/v1/auth/me", alice); got.status != http.StatusUnauthorized || got.code() != "auth.token_invalid" {
		t.Fatalf("me after disable = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": userPassword}, ""); got.status != http.StatusUnauthorized || got.code() != "auth.account_disabled" {
		t.Fatalf("login while disabled = %d code = %s", got.status, got.code())
	}
	if got := h.patch("/v1/users/"+userID, map[string]any{"status": "active"}, admin); got.status != http.StatusOK {
		t.Fatalf("enable user = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": userPassword}, ""); got.status != http.StatusOK {
		t.Fatalf("login after enable = %d code = %s", got.status, got.code())
	}
	if got := h.patch("/v1/users/"+userID, map[string]any{"status": "bogus"}, admin); got.status != http.StatusUnprocessableEntity || got.code() != "validation.invalid" {
		t.Fatalf("invalid status = %d code = %s", got.status, got.code())
	}
}

func TestUserScopesPatch(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	userID := h.createUser(admin, "alice", "alice@example.com", userPassword, nil).str("id")

	res := h.patch("/v1/users/"+userID, map[string]any{"scopes": []string{"tenant_admin"}}, admin)
	if res.status != http.StatusOK {
		t.Fatalf("grant tenant_admin = %d code = %s", res.status, res.code())
	}
	me := h.get("/v1/auth/me", h.login("alice", userPassword))
	scopes, _ := me.body["scopes"].([]any)
	if len(scopes) != 1 || scopes[0] != "tenant_admin" {
		t.Fatalf("me.scopes = %v", scopes)
	}
	// A freshly promoted administrator can manage users immediately.
	if got := h.get("/v1/users", h.login("alice", userPassword)); got.status != http.StatusOK {
		t.Fatalf("promoted admin list users = %d code = %s", got.status, got.code())
	}

	if got := h.patch("/v1/users/"+userID, map[string]any{"scopes": []string{"platform_admin"}}, admin); got.status != http.StatusForbidden || got.code() != "scope.insufficient" {
		t.Fatalf("grant platform_admin = %d code = %s", got.status, got.code())
	}
	if got := h.patch("/v1/users/"+userID, map[string]any{"scopes": []string{"bogus"}}, admin); got.status != http.StatusUnprocessableEntity {
		t.Fatalf("unknown scope = %d code = %s", got.status, got.code())
	}
}

func TestUserGroupsAreReplacedAsASet(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	groupA := h.createGroup(admin, "alpha")
	groupB := h.createGroup(admin, "beta")
	userID := h.createUser(admin, "alice", "alice@example.com", userPassword, []string{groupA}).str("id")

	groupNames := func() []string {
		me := h.get("/v1/auth/me", h.login("alice", userPassword))
		groups, _ := me.body["groups"].([]any)
		out := make([]string, 0, len(groups))
		for _, g := range groups {
			if m, ok := g.(map[string]any); ok {
				out = append(out, m["name"].(string))
			}
		}
		return out
	}
	if got := groupNames(); len(got) != 1 || got[0] != "alpha" {
		t.Fatalf("groups = %v, want [alpha]", got)
	}
	if res := h.patch("/v1/users/"+userID, map[string]any{"group_ids": []string{groupB}}, admin); res.status != http.StatusOK {
		t.Fatalf("replace groups = %d code = %s", res.status, res.code())
	}
	if got := groupNames(); len(got) != 1 || got[0] != "beta" {
		t.Fatalf("groups after replace = %v, want [beta]", got)
	}
	if res := h.patch("/v1/users/"+userID, map[string]any{"group_ids": []string{}}, admin); res.status != http.StatusOK {
		t.Fatalf("clear groups = %d code = %s", res.status, res.code())
	}
	if got := groupNames(); len(got) != 0 {
		t.Fatalf("groups after clear = %v, want []", got)
	}
}

func TestUserGroupFromAnotherTenantIsRejected(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, adminA := h.tenantFixture(platform, "alpha")
	_, adminB := h.tenantFixture(platform, "beta")
	groupB := h.createGroup(adminB, "beta-group")

	res := h.createUser(adminA, "alice", "alice@example.com", userPassword, []string{groupB})
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("foreign group = %d code = %s", res.status, res.code())
	}
	userID := h.createUser(adminA, "alice", "alice@example.com", userPassword, nil).str("id")
	if got := h.patch("/v1/users/"+userID, map[string]any{"group_ids": []string{groupB}}, adminA); got.status != http.StatusUnprocessableEntity {
		t.Fatalf("foreign group patch = %d code = %s", got.status, got.code())
	}
}

func TestPasswordResetRevokesTokensAndBumpsEpoch(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	userID := h.createUser(admin, "alice", "alice@example.com", userPassword, nil).str("id")
	access, refresh := h.refreshTokens("alice", userPassword)

	var epochBefore int64
	if err := h.pool.QueryRow(t.Context(), "SELECT auth_epoch FROM users WHERE id=$1", userID).Scan(&epochBefore); err != nil {
		t.Fatalf("epoch: %v", err)
	}
	res := h.post("/v1/users/"+userID+"/password-reset", map[string]any{"new_password": "brand-new-secret-1"}, admin)
	if res.status != http.StatusNoContent {
		t.Fatalf("password reset = %d code = %s", res.status, res.code())
	}
	var epochAfter int64
	if err := h.pool.QueryRow(t.Context(), "SELECT auth_epoch FROM users WHERE id=$1", userID).Scan(&epochAfter); err != nil {
		t.Fatalf("epoch: %v", err)
	}
	if epochAfter <= epochBefore {
		t.Fatalf("auth_epoch = %d, want > %d", epochAfter, epochBefore)
	}
	if got := h.get("/v1/auth/me", access); got.status != http.StatusUnauthorized {
		t.Fatalf("me after reset = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/auth/refresh", map[string]any{"refresh_token": refresh}, ""); got.status != http.StatusUnauthorized || got.code() != "auth.token_expired" {
		t.Fatalf("refresh after reset = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": userPassword}, ""); got.status != http.StatusUnauthorized || got.code() != "auth.invalid_credentials" {
		t.Fatalf("old password login = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": "brand-new-secret-1"}, ""); got.status != http.StatusOK {
		t.Fatalf("new password login = %d code = %s", got.status, got.code())
	}
}
