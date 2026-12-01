package policy

import (
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
)

// A cache fill that races an invalidation must not store the stale grants.
func TestCacheDropsStaleFill(t *testing.T) {
	clk := &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}
	cache := newDecisionCache(time.Hour, clk.Now)
	epoch := cache.epoch("t1")

	// Another instance reports a change while the load is in flight.
	cache.invalidateTenant("t1")
	cache.put("t1", "u1", Resource{Type: ResourceTable, ID: "tbl-1"}, epoch, []Grant{{RoleID: "stale"}})
	if _, ok := cache.get("t1", "u1", Resource{Type: ResourceTable, ID: "tbl-1"}); ok {
		t.Fatal("stale grants were cached across an invalidation")
	}

	// A fill that started after the invalidation is cached normally.
	epoch = cache.epoch("t1")
	cache.put("t1", "u1", Resource{Type: ResourceTable, ID: "tbl-1"}, epoch, []Grant{{RoleID: "fresh"}})
	grants, ok := cache.get("t1", "u1", Resource{Type: ResourceTable, ID: "tbl-1"})
	if !ok || len(grants) != 1 || grants[0].RoleID != "fresh" {
		t.Fatalf("cached grants = %v (ok=%v)", grants, ok)
	}
}

// Entries expire with the TTL so a lost notification is corrected.
func TestCacheExpiresAfterTTL(t *testing.T) {
	clk := &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}
	cache := newDecisionCache(5*time.Second, clk.Now)
	cache.put("t1", "u1", Resource{Type: ResourceApp, ID: "app1"}, cache.epoch("t1"), []Grant{{RoleID: "r"}})
	clk.Set(clk.Now().Add(5*time.Second + time.Millisecond))
	if _, ok := cache.get("t1", "u1", Resource{Type: ResourceApp, ID: "app1"}); ok {
		t.Fatal("expired grants were still served")
	}
}

// Two questions with the same type and id but a different app, table or view
// are different cache entries: the loader filters on all three.
func TestCacheKeySeparatesTheLoadTuple(t *testing.T) {
	clk := &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}
	cache := newDecisionCache(time.Hour, clk.Now)
	epoch := cache.epoch("t1")
	base := Resource{Type: ResourceTable, ID: "tbl-1", AppID: "app-1", TableID: "tbl-1"}
	cache.put("t1", "u1", base, epoch, []Grant{{RoleID: "only-app-1"}})

	for name, variant := range map[string]Resource{
		"app":   {Type: ResourceTable, ID: "tbl-1", AppID: "app-2", TableID: "tbl-1"},
		"table": {Type: ResourceTable, ID: "tbl-1", AppID: "app-1", TableID: "tbl-2"},
		"view":  {Type: ResourceTable, ID: "tbl-1", AppID: "app-1", TableID: "tbl-1", ViewID: "view-1"},
	} {
		if grants, ok := cache.get("t1", "u1", variant); ok {
			t.Fatalf("a different %s hit the entry of another load tuple: %v", name, grants)
		}
	}
	grants, ok := cache.get("t1", "u1", base)
	if !ok || len(grants) != 1 || grants[0].RoleID != "only-app-1" {
		t.Fatalf("the exact tuple missed its own entry: %v (ok=%v)", grants, ok)
	}
}
