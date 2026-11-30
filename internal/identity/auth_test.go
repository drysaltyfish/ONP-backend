package identity_test

import (
	"net/http"
	"sort"
	"strconv"
	"testing"
	"time"
)

func TestLoginLocksAfterFiveFailures(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	h.createUser(admin, "alice", "alice@example.com", userPassword, nil)

	for i := 0; i < 5; i++ {
		res := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": "wrong-password-1"}, "")
		if res.status != http.StatusUnauthorized || res.code() != "auth.invalid_credentials" {
			t.Fatalf("failure %d = %d code = %s", i+1, res.status, res.code())
		}
	}
	locked := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": userPassword}, "")
	if locked.status != http.StatusLocked || locked.code() != "auth.account_locked" {
		t.Fatalf("locked login = %d code = %s", locked.status, locked.code())
	}
	retryAfter := locked.header.Get("Retry-After")
	if retryAfter == "" {
		t.Fatal("423 response is missing Retry-After")
	}
	if n, err := strconv.Atoi(retryAfter); err != nil || n <= 0 || n > int((15*time.Minute).Seconds()) {
		t.Fatalf("Retry-After = %q", retryAfter)
	}
	// The lock holds even for the correct password.
	if got := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": "wrong-password-1"}, ""); got.status != http.StatusLocked {
		t.Fatalf("wrong password while locked = %d code = %s", got.status, got.code())
	}

	h.advance(16 * time.Minute)
	if got := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": userPassword}, ""); got.status != http.StatusOK {
		t.Fatalf("login after lock expiry = %d code = %s", got.status, got.code())
	}
}

func TestLoginSuccessResetsFailureCount(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	h.createUser(admin, "alice", "alice@example.com", userPassword, nil)

	for i := 0; i < 4; i++ {
		h.post("/v1/auth/login", map[string]any{"username": "alice", "password": "wrong-password-1"}, "")
	}
	if got := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": userPassword}, ""); got.status != http.StatusOK {
		t.Fatalf("fifth attempt with correct password = %d code = %s", got.status, got.code())
	}
	for i := 0; i < 4; i++ {
		res := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": "wrong-password-1"}, "")
		if res.status != http.StatusUnauthorized {
			t.Fatalf("post-success failure %d = %d code = %s", i+1, res.status, res.code())
		}
	}
}

func TestLoginUnknownUserIsIndistinguishable(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	h.createUser(admin, "alice", "alice@example.com", userPassword, nil)

	unknown := h.post("/v1/auth/login", map[string]any{"username": "nobody", "password": "wrong-password-1"}, "")
	wrong := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": "wrong-password-1"}, "")
	if unknown.status != http.StatusUnauthorized || unknown.code() != "auth.invalid_credentials" {
		t.Fatalf("unknown user = %d code = %s", unknown.status, unknown.code())
	}
	if wrong.status != http.StatusUnauthorized || wrong.code() != "auth.invalid_credentials" {
		t.Fatalf("wrong password = %d code = %s", wrong.status, wrong.code())
	}

	// The unknown-user path performs one dummy verification, so the two
	// responses stay within the same order of magnitude.
	unknownMedian := medianLatency(t, func() {
		h.post("/v1/auth/login", map[string]any{"username": "nobody", "password": "wrong-password-1"}, "")
	})
	wrongMedian := medianLatency(t, func() {
		h.post("/v1/auth/login", map[string]any{"username": "alice", "password": "wrong-password-1"}, "")
	})
	ratio := float64(unknownMedian) / float64(wrongMedian)
	if ratio < 0.25 || ratio > 4.0 {
		t.Fatalf("unknown/wrong latency ratio = %.2f (%v vs %v)", ratio, unknownMedian, wrongMedian)
	}
}

func medianLatency(t *testing.T, call func()) time.Duration {
	t.Helper()
	samples := make([]time.Duration, 0, 5)
	for i := 0; i < 5; i++ {
		start := time.Now()
		call()
		samples = append(samples, time.Since(start))
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	return samples[len(samples)/2]
}

func TestRefreshRotatesAndDetectsReplay(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	h.createUser(admin, "alice", "alice@example.com", userPassword, nil)

	access1, refresh1 := h.refreshTokens("alice", userPassword)
	first := h.post("/v1/auth/refresh", map[string]any{"refresh_token": refresh1}, "")
	if first.status != http.StatusOK {
		t.Fatalf("first refresh = %d code = %s", first.status, first.code())
	}
	access2, refresh2 := first.str("access_token"), first.str("refresh_token")
	if refresh2 == "" || refresh2 == refresh1 {
		t.Fatalf("refresh token was not rotated: %q -> %q", refresh1, refresh2)
	}
	if access2 == "" || access2 == access1 {
		t.Fatalf("access token was not rotated")
	}
	if got := h.get("/v1/auth/me", access2); got.status != http.StatusOK {
		t.Fatalf("me with rotated access token = %d code = %s", got.status, got.code())
	}

	replay := h.post("/v1/auth/refresh", map[string]any{"refresh_token": refresh1}, "")
	if replay.status != http.StatusUnauthorized || replay.code() != "auth.refresh_reused" {
		t.Fatalf("replay = %d code = %s", replay.status, replay.code())
	}
	if !h.audit.has("auth.refresh_reused") {
		t.Fatalf("replay was not audited: %v", h.audit.actions())
	}
	// Replay revokes the whole family, including the freshly rotated token.
	afterReplay := h.post("/v1/auth/refresh", map[string]any{"refresh_token": refresh2}, "")
	if afterReplay.status != http.StatusUnauthorized || afterReplay.code() != "auth.token_expired" {
		t.Fatalf("rotated token after replay = %d code = %s", afterReplay.status, afterReplay.code())
	}
	if got := h.post("/v1/auth/refresh", map[string]any{"refresh_token": "not-a-token"}, ""); got.status != http.StatusUnauthorized || got.code() != "auth.token_invalid" {
		t.Fatalf("unknown refresh token = %d code = %s", got.status, got.code())
	}
}

func TestRefreshRejectsDisabledUserAndSuspendedTenant(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	tenant, admin := h.tenantFixture(platform, "acme")
	userID := h.createUser(admin, "alice", "alice@example.com", userPassword, nil).str("id")
	_, refresh := h.refreshTokens("alice", userPassword)

	if got := h.patch("/v1/users/"+userID, map[string]any{"status": "disabled"}, admin); got.status != http.StatusOK {
		t.Fatalf("disable = %d", got.status)
	}
	if got := h.post("/v1/auth/refresh", map[string]any{"refresh_token": refresh}, ""); got.status != http.StatusUnauthorized || got.code() != "auth.account_disabled" {
		t.Fatalf("refresh while disabled = %d code = %s", got.status, got.code())
	}

	if got := h.patch("/v1/users/"+userID, map[string]any{"status": "active"}, admin); got.status != http.StatusOK {
		t.Fatalf("re-enable = %d", got.status)
	}
	_, refresh = h.refreshTokens("alice", userPassword)
	if got := h.patch("/v1/tenants/"+tenant, map[string]any{"status": "suspended"}, platform); got.status != http.StatusOK {
		t.Fatalf("suspend = %d", got.status)
	}
	if got := h.post("/v1/auth/refresh", map[string]any{"refresh_token": refresh}, ""); got.status != http.StatusForbidden || got.code() != "tenant.suspended" {
		t.Fatalf("refresh while suspended = %d code = %s", got.status, got.code())
	}
}

func TestLogoutRevokesOwnFamilyAndIsIdempotent(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	h.createUser(admin, "alice", "alice@example.com", userPassword, nil)

	access1, refresh1 := h.refreshTokens("alice", userPassword)
	access2, refresh2 := h.refreshTokens("alice", userPassword)

	out := h.post("/v1/auth/logout", map[string]any{"refresh_token": refresh1}, access1)
	if out.status != http.StatusNoContent {
		t.Fatalf("logout = %d code = %s", out.status, out.code())
	}
	if got := h.post("/v1/auth/refresh", map[string]any{"refresh_token": refresh1}, ""); got.status != http.StatusUnauthorized {
		t.Fatalf("refresh after logout = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/auth/refresh", map[string]any{"refresh_token": refresh2}, ""); got.status != http.StatusOK {
		t.Fatalf("other family must survive logout = %d code = %s", got.status, got.code())
	}
	// Without a body every family of the caller is revoked.
	if got := h.post("/v1/auth/logout", nil, access2); got.status != http.StatusNoContent {
		t.Fatalf("logout without body = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/auth/refresh", map[string]any{"refresh_token": refresh2}, ""); got.status != http.StatusUnauthorized {
		t.Fatalf("refresh after full logout = %d code = %s", got.status, got.code())
	}
	// Repeating logout is harmless.
	if got := h.post("/v1/auth/logout", nil, access2); got.status != http.StatusNoContent {
		t.Fatalf("repeated logout = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/auth/logout", nil, ""); got.status != http.StatusUnauthorized || got.code() != "auth.token_missing" {
		t.Fatalf("logout without token = %d code = %s", got.status, got.code())
	}
}

func TestAccessTokenInvalidAndExpired(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	h.tenantFixture(platform, "acme")
	access := h.login("acme-admin", tenantPassword)

	tampered := access[:len(access)-2] + "aa"
	if got := h.get("/v1/auth/me", tampered); got.status != http.StatusUnauthorized || got.code() != "auth.token_invalid" {
		t.Fatalf("tampered token = %d code = %s", got.status, got.code())
	}
	h.advance(16 * time.Minute)
	if got := h.get("/v1/auth/me", access); got.status != http.StatusUnauthorized || got.code() != "auth.token_expired" {
		t.Fatalf("expired token = %d code = %s", got.status, got.code())
	}
}
