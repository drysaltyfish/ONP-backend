package configsvc_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

// harness is a thin adapter over testutil.Stack: the Stack owns the database,
// the assembled service graph and the server. Only the configuration fixtures
// and assertions live here.
type harness struct {
	t      *testing.T
	stack  *testutil.Stack
	pool   *pgxpool.Pool
	svc    *configsvc.Service
	tenant string
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// testDatabase creates a fresh migrated database for a test that builds a
// second service instance; the main harness uses the Stack pool.
func testDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return testutil.Pool(t)
}

// newConfig builds an additional configuration service over an existing pool.
// It is used where a test needs a second instance or a construction-time seam
// (publisher, usage provider) app.Build does not expose.
func newConfig(pool *pgxpool.Pool) *configsvc.Service {
	// seam: configsvc 变体实例：Publisher/Usage 是构造期依赖
	return configsvc.New(configsvc.Deps{Pool: pool, Log: testLogger()})
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	stack := testutil.NewStack(t)
	h := &harness{t: t, stack: stack, pool: stack.Pool, svc: stack.Runtime.Config}
	h.tenant = stack.Seed().NewTenant().TenantID
	return h
}

func createTenantRow(t *testing.T, pool *pgxpool.Pool, name string) string {
	t.Helper()
	id := "tenant-" + name
	_, err := pool.Exec(context.Background(),
		`INSERT INTO tenants (id, name, status, created_at, updated_at) VALUES ($1,$2,'active',now(),now())`,
		id, name)
	if err != nil {
		t.Fatalf("create tenant fixture: %v", err)
	}
	return id
}

func (h *harness) createTenant(name string) string {
	h.t.Helper()
	return createTenantRow(h.t, h.pool, name)
}

// listenerCount reports how many backends currently hold the event channel.
func listenerCount(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	err := pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND query LIKE 'LISTEN onp_events%'`).Scan(&n)
	if err != nil {
		t.Fatalf("count listeners: %v", err)
	}
	return n
}

func platformActor() configsvc.Actor {
	return configsvc.Actor{UserID: "user-platform", Scopes: []string{"platform_admin"}}
}

func tenantAdminActor(tenantID string) configsvc.Actor {
	return configsvc.Actor{UserID: "user-admin", TenantID: tenantID, Scopes: []string{"tenant_admin"}}
}

func memberActor(tenantID string) configsvc.Actor {
	return configsvc.Actor{UserID: "user-member", TenantID: tenantID, Scopes: []string{"member"}}
}

// items builds a write batch from a key -> value map.
func items(t *testing.T, values map[string]any) []configsvc.Item {
	t.Helper()
	out := make([]configsvc.Item, 0, len(values))
	for key, value := range values {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal %s: %v", key, err)
		}
		out = append(out, configsvc.Item{Key: key, Value: encoded})
	}
	return out
}

func index(entries []configsvc.Entry) map[string]configsvc.Entry {
	out := make(map[string]configsvc.Entry, len(entries))
	for _, e := range entries {
		out[e.Key] = e
	}
	return out
}

func (h *harness) globalEntries() map[string]configsvc.Entry {
	h.t.Helper()
	list, err := h.svc.ReadGlobal(context.Background(), platformActor())
	if err != nil {
		h.t.Fatalf("read global: %v", err)
	}
	return index(list)
}

func (h *harness) tenantEntries(actor configsvc.Actor, tenantID string) map[string]configsvc.Entry {
	h.t.Helper()
	list, err := h.svc.ReadTenant(context.Background(), actor, tenantID)
	if err != nil {
		h.t.Fatalf("read tenant %s: %v", tenantID, err)
	}
	return index(list)
}

func assertEntry(t *testing.T, entries map[string]configsvc.Entry, key string, wantValue any, wantSource string) {
	t.Helper()
	e, ok := entries[key]
	if !ok {
		t.Fatalf("entry %s missing", key)
	}
	if e.Value != wantValue {
		t.Fatalf("%s value = %#v, want %#v", key, e.Value, wantValue)
	}
	if e.Source != wantSource {
		t.Fatalf("%s source = %q, want %q", key, e.Source, wantSource)
	}
}

// auditCount reports how many audit rows the real audit sink persisted for an
// action, the same production write path the stack assembles.
func (h *harness) auditCount(action string) int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM audit_logs WHERE action=$1", action).Scan(&n); err != nil {
		h.t.Fatalf("count audit rows: %v", err)
	}
	return n
}

func (h *harness) countVersions(scope, tenantID string) int {
	h.t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		"SELECT COUNT(*) FROM config_versions WHERE scope = $1 AND tenant_id = $2", scope, tenantID).Scan(&n); err != nil {
		h.t.Fatalf("count versions: %v", err)
	}
	return n
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}
