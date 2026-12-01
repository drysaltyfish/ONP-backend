package policy_test

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/policy"
)

// The invalidation kinds are a cross-slice contract dispatched by string. They
// are defined once in platform/events; identity and policy only carry aliases.
// A re-hardcoded literal on either side compiles, silently stops matching the
// other side's notifications and degrades F-PRM-006 to the CacheTTL fallback,
// so the aliases are pinned here.
func TestEventKindsHaveOneSource(t *testing.T) {
	for name, got := range map[string][2]string{
		"identity auth":  {identity.EventAuthChanged, events.KindAuthChanged},
		"identity authz": {identity.EventAuthzChanged, events.KindAuthzChanged},
		"policy auth":    {policy.EventAuthChanged, events.KindAuthChanged},
		"policy authz":   {policy.EventAuthzChanged, events.KindAuthzChanged},
	} {
		if got[0] != got[1] {
			t.Fatalf("%s kind = %q, want the platform constant %q", name, got[0], got[1])
		}
	}
}
