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
	cache.put("t1", "u1", ResourceTable, "tbl-1", epoch, []Grant{{RoleID: "stale"}})
	if _, ok := cache.get("t1", "u1", ResourceTable, "tbl-1"); ok {
		t.Fatal("stale grants were cached across an invalidation")
	}

	// A fill that started after the invalidation is cached normally.
	epoch = cache.epoch("t1")
	cache.put("t1", "u1", ResourceTable, "tbl-1", epoch, []Grant{{RoleID: "fresh"}})
	grants, ok := cache.get("t1", "u1", ResourceTable, "tbl-1")
	if !ok || len(grants) != 1 || grants[0].RoleID != "fresh" {
		t.Fatalf("cached grants = %v (ok=%v)", grants, ok)
	}
}

// Entries expire with the TTL so a lost notification is corrected.
func TestCacheExpiresAfterTTL(t *testing.T) {
	clk := &clock.Fixed{T: time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)}
	cache := newDecisionCache(5*time.Second, clk.Now)
	cache.put("t1", "u1", ResourceApp, "app1", cache.epoch("t1"), []Grant{{RoleID: "r"}})
	clk.Set(clk.Now().Add(5*time.Second + time.Millisecond))
	if _, ok := cache.get("t1", "u1", ResourceApp, "app1"); ok {
		t.Fatal("expired grants were still served")
	}
}
