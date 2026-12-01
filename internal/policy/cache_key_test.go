package policy_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/policy"
)

// isolatedCache builds a policy instance that owns its decision cache and has
// no event listener: the fixtures cannot invalidate it behind the test's back,
// so the cache key is the only thing that decides whether the second question
// is answered from the first answer's entry. It is a variant Deps, not a new
// assembly site: the package constructs policy services only through
// newPolicyService.
func isolatedCache(h *harness) *policy.Service {
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	return newPolicyService(policy.Deps{Pool: h.Pool, Log: log, CacheTTL: time.Hour})
}

// The decision cache key must be the same tuple the grant loader filters on:
// tenant, user, resource type and id, app, table and view. A resource id is
// only unique inside one application (and one table level), so two questions
// that differ in app or table must never share one cache entry. The first
// question here is the denying one: an entry written for the app without a
// binding must not answer the question about the app that has one.
func TestDecisionCacheSeparatesApps(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	bare := h.app(tenant, owner)
	bound := h.app(tenant, owner)
	member := h.user(tenant, "member")
	h.bind(t, tenant, bound, h.roleFor(t, bound, policy.SystemReader),
		policy.PrincipalUser, member, policy.BindApp, bound)

	svc := isolatedCache(h)
	ctx := context.Background()
	sub := policy.Subject{TenantID: tenant, UserID: member}
	// Same subject, same resource id, two apps: the first app has no binding.
	bareDecision, err := svc.Decide(ctx, sub, serviceTableResource(tenant, bare, "tbl-shared"), policy.PermTableRead)
	if err != nil {
		t.Fatalf("decide bare app: %v", err)
	}
	mustDeny(t, bareDecision, policy.CodePermDenied)
	// The cached denial of the bare app must not answer for the bound app.
	boundDecision, err := svc.Decide(ctx, sub, serviceTableResource(tenant, bound, "tbl-shared"), policy.PermTableRead)
	if err != nil {
		t.Fatalf("decide bound app: %v", err)
	}
	mustAllow(t, boundDecision)
}

// The same invariant at the table level: two table bindings of one app differ
// only in the table id, so a cached denial for one table must not answer for
// the other table.
func TestDecisionCacheSeparatesTables(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	app := h.app(tenant, owner)
	bareTable, _ := h.table(tenant, owner, app)
	boundTable, _ := h.table(tenant, owner, app)
	member := h.user(tenant, "member")
	h.bind(t, tenant, app, h.roleFor(t, app, policy.SystemReader),
		policy.PrincipalUser, member, policy.BindTable, boundTable)

	svc := isolatedCache(h)
	ctx := context.Background()
	sub := policy.Subject{TenantID: tenant, UserID: member}
	// Same app and same question id, but the table the grants are loaded for
	// differs: the bare table is denied first, the bound table after.
	bare := policy.Resource{Type: policy.ResourceTable, ID: "tbl-shared", TenantID: tenant,
		AppID: app, TableID: bareTable}
	bound := policy.Resource{Type: policy.ResourceTable, ID: "tbl-shared", TenantID: tenant,
		AppID: app, TableID: boundTable}
	bareDecision, err := svc.Decide(ctx, sub, bare, policy.PermTableRead)
	if err != nil {
		t.Fatalf("decide bare table: %v", err)
	}
	mustDeny(t, bareDecision, policy.CodePermDenied)
	boundDecision, err := svc.Decide(ctx, sub, bound, policy.PermTableRead)
	if err != nil {
		t.Fatalf("decide bound table: %v", err)
	}
	mustAllow(t, boundDecision)
}
