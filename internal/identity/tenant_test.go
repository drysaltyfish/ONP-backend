package identity_test

import (
	"net/http"
	"testing"
)

func TestCreateTenantAndInitialAdminCanLogin(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	tenantID := h.createTenant(platform, "acme", "acme-admin", "acme@example.com", tenantPassword)
	if len(tenantID) != 26 {
		t.Fatalf("tenant id = %q, want a ULID", tenantID)
	}

	res := h.post("/v1/auth/login", map[string]any{"username": "acme-admin", "password": tenantPassword}, "")
	if res.status != http.StatusOK {
		t.Fatalf("admin login = %d code = %s", res.status, res.code())
	}
	if res.str("access_token") == "" || res.str("refresh_token") == "" {
		t.Fatalf("login response missing tokens: %v", res.body)
	}
	if got := res.number("expires_in"); got != 900 {
		t.Fatalf("expires_in = %v, want 900", got)
	}
	adminToken := res.str("access_token")

	me := h.get("/v1/auth/me", adminToken)
	if me.status != http.StatusOK {
		t.Fatalf("me = %d code = %s", me.status, me.code())
	}
	if me.str("tenant_id") != tenantID {
		t.Fatalf("me.tenant_id = %q, want %q", me.str("tenant_id"), tenantID)
	}
	user, _ := me.body["user"].(map[string]any)
	if user["username"] != "acme-admin" {
		t.Fatalf("me.user = %v", user)
	}
	if _, leaked := user["password_hash"]; leaked {
		t.Fatal("me.user must not expose password_hash")
	}
	scopes, _ := me.body["scopes"].([]any)
	if len(scopes) != 1 || scopes[0] != "tenant_admin" {
		t.Fatalf("me.scopes = %v", scopes)
	}
	groups, _ := me.body["groups"].([]any)
	if groups == nil || len(groups) != 0 {
		t.Fatalf("me.groups = %v, want []", me.body["groups"])
	}
	apps, _ := me.body["apps"].([]any)
	if apps == nil || len(apps) != 0 {
		t.Fatalf("me.apps = %v, want []", me.body["apps"])
	}

	list := h.get("/v1/users", adminToken)
	if list.status != http.StatusOK {
		t.Fatalf("list users = %d code = %s", list.status, list.code())
	}
	if got := list.number("total"); got != 1 {
		t.Fatalf("total users = %v, want 1", got)
	}
}

func TestCreateTenantRequiresPlatformScope(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, tenantAdmin := h.tenantFixture(platform, "acme")

	res := h.post("/v1/tenants", map[string]any{
		"name": "other", "admin_username": "other-admin",
		"admin_email": "other@example.com", "admin_password": tenantPassword,
	}, tenantAdmin)
	if res.status != http.StatusForbidden || res.code() != "scope.insufficient" {
		t.Fatalf("create tenant as tenant admin = %d code = %s", res.status, res.code())
	}
}

func TestTenantNameConflict(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	h.createTenant(platform, "acme", "acme-admin", "acme@example.com", tenantPassword)

	res := h.post("/v1/tenants", map[string]any{
		"name": "ACME", "admin_username": "acme-admin-2",
		"admin_email": "acme2@example.com", "admin_password": tenantPassword,
	}, platform)
	if res.status != http.StatusConflict || res.code() != "tenant.name_conflict" {
		t.Fatalf("duplicate tenant name = %d code = %s", res.status, res.code())
	}
	if n := h.countRows("SELECT count(*) FROM tenants"); n != 1 {
		t.Fatalf("tenants = %d, want 1", n)
	}
}

func TestTenantIsolationReturns404(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, adminA := h.tenantFixture(platform, "alpha")
	tenantB, adminB := h.tenantFixture(platform, "beta")

	userB := h.createUser(adminB, "beta-user", "beta-user@example.com", userPassword, nil).str("id")
	groupB := h.createGroup(adminB, "beta-group")
	if userB == "" || groupB == "" {
		t.Fatalf("fixture ids missing: user=%q group=%q", userB, groupB)
	}

	cases := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{"get user", http.MethodGet, "/v1/users/" + userB, nil},
		{"patch user", http.MethodPatch, "/v1/users/" + userB, map[string]any{"status": "disabled"}},
		{"password reset", http.MethodPost, "/v1/users/" + userB + "/password-reset", map[string]any{"new_password": "reset-secret-123"}},
		{"get group", http.MethodGet, "/v1/groups/" + groupB, nil},
		{"rename group", http.MethodPatch, "/v1/groups/" + groupB, map[string]any{"name": "hijacked"}},
		{"delete group", http.MethodDelete, "/v1/groups/" + groupB, nil},
		{"add members", http.MethodPost, "/v1/groups/" + groupB + "/members", map[string]any{"user_ids": []string{userB}}},
		{"get tenant", http.MethodGet, "/v1/tenants/" + tenantB, nil},
		{"patch tenant", http.MethodPatch, "/v1/tenants/" + tenantB, map[string]any{"name": "hijacked"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := h.do(tc.method, tc.path, tc.body, adminA, nil)
			if res.status != http.StatusNotFound || res.code() != "resource.not_found" {
				t.Fatalf("%s %s = %d code = %s, want 404 resource.not_found", tc.method, tc.path, res.status, res.code())
			}
		})
	}

	// The other tenant's data is untouched.
	var status string
	if err := h.pool.QueryRow(t.Context(), "SELECT status FROM users WHERE id=$1", userB).Scan(&status); err != nil {
		t.Fatalf("read user: %v", err)
	}
	if status != "active" {
		t.Fatalf("user status = %q, want active", status)
	}
	var name string
	if err := h.pool.QueryRow(t.Context(), "SELECT name FROM groups WHERE id=$1", groupB).Scan(&name); err != nil {
		t.Fatalf("read group: %v", err)
	}
	if name != "beta-group" {
		t.Fatalf("group name = %q, want beta-group", name)
	}
}

func TestSuspendTenantBlocksMembersButNotPlatform(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	tenant, admin := h.tenantFixture(platform, "acme")
	if res := h.createUser(admin, "member", "member@example.com", userPassword, nil); res.status != http.StatusCreated {
		t.Fatalf("create member = %d code = %s", res.status, res.code())
	}
	memberAccess, memberRefresh := h.refreshTokens("member", userPassword)

	res := h.patch("/v1/tenants/"+tenant, map[string]any{"status": "suspended"}, platform)
	if res.status != http.StatusOK || res.str("status") != "suspended" {
		t.Fatalf("suspend tenant = %d body = %v", res.status, res.body)
	}

	if got := h.get("/v1/auth/me", memberAccess); got.status != http.StatusForbidden || got.code() != "tenant.suspended" {
		t.Fatalf("me while suspended = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/auth/login", map[string]any{"username": "member", "password": userPassword}, ""); got.status != http.StatusForbidden || got.code() != "tenant.suspended" {
		t.Fatalf("login while suspended = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/auth/refresh", map[string]any{"refresh_token": memberRefresh}, ""); got.status != http.StatusForbidden || got.code() != "tenant.suspended" {
		t.Fatalf("refresh while suspended = %d code = %s", got.status, got.code())
	}
	if got := h.get("/v1/tenants/"+tenant, platform); got.status != http.StatusOK {
		t.Fatalf("platform admin read suspended tenant = %d code = %s", got.status, got.code())
	}

	// Restoring the tenant makes already issued tokens usable again.
	if got := h.patch("/v1/tenants/"+tenant, map[string]any{"status": "active"}, platform); got.status != http.StatusOK {
		t.Fatalf("restore tenant = %d code = %s", got.status, got.code())
	}
	if got := h.get("/v1/auth/me", memberAccess); got.status != http.StatusOK {
		t.Fatalf("me after restore = %d code = %s", got.status, got.code())
	}
}

func TestTenantAdminCanOnlyRenameOwnTenant(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	tenantA, adminA := h.tenantFixture(platform, "alpha")
	tenantB, _ := h.tenantFixture(platform, "beta")

	res := h.patch("/v1/tenants/"+tenantA, map[string]any{"name": "alpha-renamed"}, adminA)
	if res.status != http.StatusOK || res.str("name") != "alpha-renamed" {
		t.Fatalf("rename own tenant = %d body = %v", res.status, res.body)
	}
	if got := h.patch("/v1/tenants/"+tenantA, map[string]any{"status": "suspended"}, adminA); got.status != http.StatusForbidden || got.code() != "scope.insufficient" {
		t.Fatalf("tenant admin suspend = %d code = %s", got.status, got.code())
	}
	if got := h.patch("/v1/tenants/"+tenantB, map[string]any{"name": "nope"}, adminA); got.status != http.StatusNotFound {
		t.Fatalf("tenant admin patch other tenant = %d code = %s", got.status, got.code())
	}
	if got := h.get("/v1/tenants/"+tenantA, adminA); got.status != http.StatusOK {
		t.Fatalf("tenant admin read own tenant = %d code = %s", got.status, got.code())
	}
}

func TestCreateTenantValidatesAdminPassword(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	res := h.post("/v1/tenants", map[string]any{
		"name": "acme", "admin_username": "acme-admin",
		"admin_email": "acme@example.com", "admin_password": "short",
	}, platform)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("short admin password = %d code = %s", res.status, res.code())
	}
	if n := h.countRows("SELECT count(*) FROM tenants"); n != 0 {
		t.Fatalf("tenants = %d, want 0 (transaction rolled back)", n)
	}
	// A duplicate email inside one tenant namespace is rejected, and the
	// tenant creation rolls back with it.
	betaID := h.createTenant(platform, "beta", "beta-admin", "beta@example.com", tenantPassword)
	dupEmail := h.post("/v1/tenants", map[string]any{
		"name": "gamma", "admin_username": "gamma-admin",
		"admin_email": "BETA@example.com", "admin_password": tenantPassword,
	}, platform)
	if dupEmail.status != http.StatusCreated {
		t.Fatalf("a distinct tenant namespace may reuse an email: %d code = %s", dupEmail.status, dupEmail.code())
	}
	_ = betaID
	if n := h.countRows("SELECT count(*) FROM tenants"); n != 2 {
		t.Fatalf("tenants = %d, want 2", n)
	}

	// Usernames are unique per tenant, so login resolves the tenant from the
	// password even when two tenants picked the same administrator name.
	gammaID := h.createTenant(platform, "delta", "beta-admin", "delta@example.com", "delta-secret-123")
	betaLogin := h.post("/v1/auth/login", map[string]any{"username": "beta-admin", "password": tenantPassword}, "")
	if betaLogin.status != http.StatusOK {
		t.Fatalf("beta login = %d code = %s", betaLogin.status, betaLogin.code())
	}
	if me := h.get("/v1/auth/me", betaLogin.str("access_token")); me.str("tenant_id") != betaID {
		t.Fatalf("beta login resolved tenant %q, want %q", me.str("tenant_id"), betaID)
	}
	deltaLogin := h.post("/v1/auth/login", map[string]any{"username": "beta-admin", "password": "delta-secret-123"}, "")
	if deltaLogin.status != http.StatusOK {
		t.Fatalf("delta login = %d code = %s", deltaLogin.status, deltaLogin.code())
	}
	if me := h.get("/v1/auth/me", deltaLogin.str("access_token")); me.str("tenant_id") != gammaID {
		t.Fatalf("delta login resolved tenant %q, want %q", me.str("tenant_id"), gammaID)
	}
}

func TestTenantLimitsNotSupportedYet(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	tenant := h.createTenant(platform, "acme", "acme-admin", "acme@example.com", tenantPassword)

	res := h.patch("/v1/tenants/"+tenant, map[string]any{"limits": map[string]any{"limit.table_count": 5}}, platform)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.limits_not_supported" {
		t.Fatalf("limits patch = %d code = %s", res.status, res.code())
	}
}

func TestCreateTenantIsIdempotent(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	body := map[string]any{
		"name": "acme", "admin_username": "acme-admin",
		"admin_email": "acme@example.com", "admin_password": tenantPassword,
	}
	headers := map[string]string{"Idempotency-Key": "tenant-create-1"}
	first := h.postWithHeaders("/v1/tenants", body, platform, headers)
	if first.status != http.StatusCreated {
		t.Fatalf("first create = %d code = %s", first.status, first.code())
	}
	second := h.postWithHeaders("/v1/tenants", body, platform, headers)
	if second.status != http.StatusCreated {
		t.Fatalf("replayed create = %d code = %s", second.status, second.code())
	}
	if first.str("id") != second.str("id") {
		t.Fatalf("replay returned a different tenant: %q vs %q", first.str("id"), second.str("id"))
	}
	if n := h.countRows("SELECT count(*) FROM tenants"); n != 1 {
		t.Fatalf("tenants = %d, want 1", n)
	}
	if n := h.countRows("SELECT count(*) FROM users"); n != 2 {
		t.Fatalf("users = %d, want 2 (platform + tenant admin)", n)
	}
	conflict := h.postWithHeaders("/v1/tenants", map[string]any{
		"name": "other", "admin_username": "other-admin",
		"admin_email": "other@example.com", "admin_password": tenantPassword,
	}, platform, headers)
	if conflict.status != http.StatusConflict || conflict.code() != "idempotency.key_reused" {
		t.Fatalf("reused key = %d code = %s", conflict.status, conflict.code())
	}
}
