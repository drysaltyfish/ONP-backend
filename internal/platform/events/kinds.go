package events

// Event kinds that more than one slice publishes or consumes. The bus
// dispatches by string kind, so the literal is a cross-slice contract: defined
// once here, a typo or a drift is a compile error instead of a subscription
// that silently never matches and degrades to the cache TTL fallback
// (spec.md §3, ADR-0003).
const (
	// KindAuthChanged announces authentication-state changes (status, scopes,
	// tenant, epoch) that invalidate session and decision caches.
	KindAuthChanged = "auth.changed"
	// KindAuthzChanged announces role, binding, group-membership or scope
	// changes that invalidate decision caches.
	KindAuthzChanged = "authz.changed"
)
