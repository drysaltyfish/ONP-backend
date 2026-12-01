// Package configsvc implements platform configuration, per-tenant limit
// evaluation, feature switches and the in-process rate limiter.
//
// # Wiring
//
// The service is composed once in internal/app and its routes are mounted on
// the versioned router:
//
//	cfgSvc := configsvc.New(configsvc.Deps{Pool: pool, Audit: audit, Log: log, Usage: usageProvider})
//	bus.Subscribe(configsvc.EventConfigChanged, cfgSvc.OnEvent)
//	cfgSvc.Start(ctx) // 5s reconciliation loop; stop with cfgSvc.Close()
//	// server.Deps.Mount = httpx.Mount(r, append(identity.Routes(), cfgSvc.Routes()...))
//	// v1.Use(cfgSvc.RateLimit()) wires the tenant/user token buckets after auth.
//
// Feature switches are enforced per endpoint:
//
//	// r.With(cfgSvc.RequireFeature("workflow")).Post("/workflows", handler)
//
// # Limit evaluation
//
// cfgSvc.Limits() is the single limit service. It implements
// pagination.LimitProvider (PageLimit) and exposes typed checks:
// CheckAdd for resource counts (409), Check for request shapes (422) and
// CheckConnections for collaboration connections (429). Every limit is read
// from the same cached snapshot as configuration; there is no second store.
//
// # Usage
//
// /admin/usage reads the injected UsageProvider. Until the data slices land,
// pass nil and the endpoint reports zeros; slices 06, 07 and 10 provide the
// counters.
//
// # Tenant PATCH limits handoff
//
// The identity slice owns PATCH /v1/tenants/{tenant_id}. Its limits placeholder
// (validation.limits_not_supported) is replaced by calling
// configsvc.Service.SetTenantLimits with the tenant administrator actor and the
// request limits map; the map is written as limit.* tenant overrides and
// returns the same validation errors as PUT /v1/admin/tenants/{id}/config.
// This wiring is intentionally left to the composition root because this slice
// must not modify the identity handler.
package configsvc
