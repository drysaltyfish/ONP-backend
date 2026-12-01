package configsvc_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Acceptance: two instances on the same database. Instance A writes, instance
// B reads the new value within one second through PostgreSQL LISTEN/NOTIFY.
func TestHotUpdatePropagatesToSecondInstance(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	url := testutil.URL(t)
	poolA, err := db.Open(ctx, url)
	if err != nil {
		t.Fatalf("open pool A: %v", err)
	}
	t.Cleanup(poolA.Close)
	poolB, err := db.Open(ctx, url)
	if err != nil {
		t.Fatalf("open pool B: %v", err)
	}
	t.Cleanup(poolB.Close)

	log := testLogger()
	// seam: configsvc 双实例热更新：验证跨实例通知
	svcA := configsvc.New(configsvc.Deps{Pool: poolA, Log: log})
	// seam: configsvc 双实例热更新：验证跨实例通知
	svcB := configsvc.New(configsvc.Deps{Pool: poolB, Log: log})
	t.Cleanup(svcA.Close)
	t.Cleanup(svcB.Close)
	busA := events.NewBus(poolA, log)
	busB := events.NewBus(poolB, log)
	busA.Subscribe(configsvc.EventConfigChanged, svcA.OnEvent)
	busB.Subscribe(configsvc.EventConfigChanged, svcB.OnEvent)
	busA.Start(ctx)
	busB.Start(ctx)
	t.Cleanup(busB.Close)
	t.Cleanup(busA.Close)

	tenant := createTenantRow(t, poolA, "acme")
	waitFor(t, 10*time.Second, "both instances listening", func() bool {
		return listenerCount(t, poolA) >= 2
	})

	if got := svcB.Snapshot(tenant).Int(configsvc.KeyAppCount); got != 200 {
		t.Fatalf("warm value = %d, want 200", got)
	}
	start := time.Now()
	if _, err := svcA.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyAppCount: 42})); err != nil {
		t.Fatalf("write on A: %v", err)
	}
	waitFor(t, time.Second, "instance B applies the change", func() bool {
		return svcB.Snapshot(tenant).Int(configsvc.KeyAppCount) == 42
	})
	elapsed := time.Since(start)
	if elapsed >= time.Second {
		t.Fatalf("propagation took %s, want < 1s (A version %d, B version %d)",
			elapsed, maxVersionOf(t, poolA, configsvc.ScopeGlobal, ""), maxVersionOf(t, poolB, configsvc.ScopeGlobal, ""))
	}
	t.Logf("hot update propagated to the second instance in %s", elapsed)
}

func maxVersionOf(t *testing.T, pool *pgxpool.Pool, scope, tenantID string) int64 {
	t.Helper()
	var v int64
	if err := pool.QueryRow(context.Background(),
		"SELECT COALESCE(MAX(version),0) FROM config_versions WHERE scope=$1 AND tenant_id=$2", scope, tenantID).Scan(&v); err != nil {
		t.Fatalf("max version: %v", err)
	}
	return v
}

// Reconciliation repairs a lost notification: an instance that never receives
// the event still converges within the 5 second budget.
func TestReconcileRepairsLostNotification(t *testing.T) {
	if configsvc.DefaultReconcileInterval != 5*time.Second {
		t.Fatalf("reconcile interval = %s, want 5s", configsvc.DefaultReconcileInterval)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pool := testDatabase(t)
	log := testLogger()
	// seam: configsvc writer/reader 双实例：验证 LISTEN 通知与缓存刷新
	writer := configsvc.New(configsvc.Deps{Pool: pool, Log: log})
	// seam: configsvc writer/reader 双实例：验证 LISTEN 通知与缓存刷新
	reader := configsvc.New(configsvc.Deps{Pool: pool, Log: log})
	reader.Start(ctx)
	t.Cleanup(reader.Close)

	tenant := createTenantRow(t, pool, "acme")
	if got := reader.Snapshot(tenant).Int(configsvc.KeyAppCount); got != 200 {
		t.Fatalf("warm value = %d, want 200", got)
	}
	start := time.Now()
	if _, err := writer.SetGlobal(ctx, platformActor(), items(t, map[string]any{configsvc.KeyAppCount: 77})); err != nil {
		t.Fatalf("write: %v", err)
	}
	waitFor(t, 12*time.Second, "reconciliation applies the change", func() bool {
		return reader.Snapshot(tenant).Int(configsvc.KeyAppCount) == 77
	})
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("reconciliation took %s, want <= 5s plus slack", elapsed)
	}
}

type capturePublisher struct {
	mu     sync.Mutex
	events []ports.Event
}

func (c *capturePublisher) Publish(_ context.Context, _ pgx.Tx, ev ports.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
	return nil
}

func (c *capturePublisher) all() []ports.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ports.Event(nil), c.events...)
}

// A tenant write names the tenant so peers invalidate only that scope; a
// global write names no tenant so every instance drops every view.
func TestNotificationsCarryScope(t *testing.T) {
	h := newHarness(t)
	pub := &capturePublisher{}
	// seam: configsvc 变体实例：注入 Publisher 验证通知载荷
	svc := configsvc.New(configsvc.Deps{Pool: h.pool, Log: testLogger(), Publisher: pub})
	if _, err := svc.SetTenant(context.Background(), platformActor(), h.tenant, items(t, map[string]any{configsvc.KeyAppCount: 5})); err != nil {
		t.Fatalf("tenant write: %v", err)
	}
	if _, err := svc.SetGlobal(context.Background(), platformActor(), items(t, map[string]any{configsvc.KeyTableCount: 5})); err != nil {
		t.Fatalf("global write: %v", err)
	}
	events := pub.all()
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	if events[0].Kind != configsvc.EventConfigChanged || events[0].TenantID != h.tenant || events[0].Version == 0 {
		t.Fatalf("tenant event = %#v", events[0])
	}
	if events[1].TenantID != "" || events[1].Version == 0 {
		t.Fatalf("global event = %#v", events[1])
	}
}
