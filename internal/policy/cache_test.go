package policy_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/testutil"
)

// waitForListener waits until at least n connections are parked on the event
// channel, so a test notification cannot race the LISTEN.
func (h *harness) waitForListener(tb testing.TB, n int) {
	tb.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var count int
		err := h.Pool.QueryRow(context.Background(),
			"SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() "+
				"AND query LIKE 'LISTEN onp_events%'").Scan(&count)
		if err == nil && count >= n {
			return
		}
		if time.Now().After(deadline) {
			tb.Fatalf("event listener did not start (count=%d err=%v)", count, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A second instance sees a new binding through LISTEN/NOTIFY: its cached
// denial is dropped when the authorization change event arrives.
func TestCacheInvalidationAcrossInstances(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	member := h.user(tenant, "member")

	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	// The peer is the package's one policy assembly point: a second instance
	// with its own cache, so the notification, not the first instance, must
	// drop the entry.
	peer := newPolicyService(policy.Deps{
		Pool: h.Pool, Log: log,
		CacheTTL: time.Hour, // a notification, not the TTL, must do the work
	})
	bus := events.NewBus(h.Pool, log)
	bus.Subscribe(policy.EventAuthzChanged, peer.OnEvent)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus.Start(ctx)
	defer bus.Close()
	// The stack runs its own event listener; the peer is the second one.
	h.waitForListener(t, 2)

	sub := policy.Subject{TenantID: tenant, UserID: member}
	res := serviceTableResource(tenant, app, "tbl-1")
	if d, err := peer.Decide(ctx, sub, res, policy.PermRecordRead); err != nil {
		t.Fatalf("peer decide: %v", err)
	} else if d.Allowed {
		t.Fatalf("peer allowed a record read before any binding")
	}

	h.bind(t, tenant, app, h.roleFor(t, app, policy.SystemReader), policy.PrincipalUser, member, policy.BindApp, app)

	deadline := time.Now().Add(10 * time.Second)
	for {
		d, err := peer.Decide(ctx, sub, res, policy.PermRecordRead)
		if err != nil {
			t.Fatalf("peer decide: %v", err)
		}
		if d.Allowed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("peer instance did not see the new binding after authz.changed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A missed notification is corrected at most one CacheTTL later: the cached
// grants are rebuilt on the next decision.
func TestCacheTTLFallback(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	member := h.user(tenant, "member")

	sub := policy.Subject{TenantID: tenant, UserID: member}
	res := serviceTableResource(tenant, app, "tbl-1")
	mustDeny(t, h.decide(context.Background(), sub, res, policy.PermRecordRead), policy.CodePermDenied)

	// Insert a binding behind the service's back: no event is published.
	role := h.roleFor(t, app, policy.SystemReader)
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO role_bindings (id, tenant_id, app_id, role_id, principal_type, principal_id, resource_type, resource_id, created_at) "+
			"VALUES ($1,$2,$3,$4,'user',$5,'app',$3,$6)",
		testIDs.New(), tenant, app, role.ID, member, time.Now().UTC()); err != nil {
		t.Fatalf("insert binding: %v", err)
	}

	// The cached denial is still served inside the TTL window.
	mustDeny(t, h.decide(context.Background(), sub, res, policy.PermRecordRead), policy.CodePermDenied)

	// Stack builds the production service with the default cache TTL, so a
	// missed notification is corrected after the real interval. Poll instead of
	// sleeping one fixed window: the refresh goroutine runs late by an amount
	// that tracks the gate's own parallelism, and the assertion is "corrected
	// eventually", not "corrected at exactly TTL+1s".
	budget := waitBudget(time.Second)
	deadline := time.Now().Add(policy.DefaultCacheTTL + budget)
	for {
		d := h.decide(context.Background(), sub, res, policy.PermRecordRead)
		if d.Allowed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cached denial was not corrected within %s (still %q: %s)",
				policy.DefaultCacheTTL+budget, d.Code, d.Reason)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Revocation takes effect on the very next decision of the instance that
// performed it: the local cache is invalidated after commit.
func TestBindingRevocationIsImmediate(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	member := h.user(tenant, "member")

	binding := h.bind(t, tenant, app, h.roleFor(t, app, policy.SystemReader), policy.PrincipalUser, member, policy.BindApp, app)
	ctx := context.Background()
	sub := policy.Subject{TenantID: tenant, UserID: member}
	res := serviceTableResource(tenant, app, "tbl-1")
	mustAllow(t, h.decide(ctx, sub, res, policy.PermTableRead))

	if err := h.Runtime.Policy.DeleteBinding(h.as(tenant, owner), app, binding.ID); err != nil {
		t.Fatalf("delete binding: %v", err)
	}
	mustDeny(t, h.decide(ctx, sub, res, policy.PermTableRead), policy.CodePermDenied)
}

// The management surface only accepts authorizable callers: an ungranted
// member is refused, a tenant administrator is allowed, and a platform
// administrator (no tenant) has no app-role authority.
func TestRoleManagementAuthorization(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	stranger := h.user(tenant, "stranger")

	body := map[string]any{"name": "auditor", "permissions": map[string]any{"table": []string{"read"}}}

	res := h.do("POST", "/v1/apps/"+app+"/roles", body, tenant, stranger, "member")
	if res.status != 403 || res.code() != policy.CodePermDenied {
		t.Fatalf("ungranted member create role: status=%d code=%q", res.status, res.code())
	}

	// A platform administrator has no tenant, so app-scoped roles are out of
	// their management plane reach. The session is a real one: the testing
	// credential is tenant-scoped and cannot express a tenant-less principal.
	admin, err := h.Runtime.Identity.Bootstrap(context.Background(), "root", "root@example.com", testutil.DefaultPassword)
	if err != nil {
		t.Fatalf("bootstrap platform administrator: %v", err)
	}
	res = h.doWith(h.LoginAs(admin.UserID), "POST", "/v1/apps/"+app+"/roles", body)
	if res.status != 403 || res.code() != policy.CodeScopeInsufficient {
		t.Fatalf("platform admin create role: status=%d code=%q", res.status, res.code())
	}

	res = h.do("POST", "/v1/apps/"+app+"/roles", body, tenant, stranger, "tenant_admin")
	if res.status != 201 {
		t.Fatalf("tenant admin create role: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}

	res = h.do("GET", "/v1/apps/"+app+"/roles", nil, tenant, "", "")
	if res.status != 401 || res.code() != "auth.token_missing" {
		t.Fatalf("anonymous list roles: status=%d code=%q", res.status, res.code())
	}
}

// BenchmarkDecideCacheHit exercises the cached decision path: subject and
// resource are resolved once, then every decision is served from the process
// cache plus the pure evaluator.
func BenchmarkDecideCacheHit(b *testing.B) {
	svc, tenant, owner, app := newBenchService(b)

	ctx := context.Background()
	sub := policy.Subject{TenantID: tenant, UserID: owner}
	res := serviceTableResource(tenant, app, "tbl-1")
	if d, err := svc.Decide(ctx, sub, res, policy.PermRecordRead); err != nil || !d.Allowed {
		b.Fatalf("warm-up decision failed: %v %v", d, err)
	}
	hitsBefore, _ := svc.CacheStats()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d, err := svc.Decide(ctx, sub, res, policy.PermRecordRead)
		if err != nil || !d.Allowed {
			b.Fatalf("cached decision failed: %v %v", d, err)
		}
	}
	b.StopTimer()
	if hits, _ := svc.CacheStats(); hits <= hitsBefore {
		b.Fatalf("decisions were not served from the cache (hits %d -> %d)", hitsBefore, hits)
	}
}

// The cached path stays far below the p95 <= 5 ms target; the assertion uses
// the mean with a wide margin so it is not a timing flake.
func TestCacheHitLatency(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)

	ctx := context.Background()
	sub := policy.Subject{TenantID: tenant, UserID: owner}
	res := serviceTableResource(tenant, app, "tbl-1")
	mustAllow(t, h.decide(ctx, sub, res, policy.PermRecordRead))

	const iterations = 500
	start := time.Now()
	for i := 0; i < iterations; i++ {
		mustAllow(t, h.decide(ctx, sub, res, policy.PermRecordRead))
	}
	mean := time.Since(start) / iterations
	if mean > 5*time.Millisecond {
		t.Fatalf("mean cached decision = %v, want <= 5ms", mean)
	}
}
