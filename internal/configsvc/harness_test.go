package configsvc_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMain(m *testing.M) { testutil.Main(m) }

type auditRecorder struct {
	mu     sync.Mutex
	events []ports.AuditEvent
}

func (a *auditRecorder) Record(_ context.Context, _ pgx.Tx, ev ports.AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, ev)
	return nil
}

func (a *auditRecorder) all() []ports.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]ports.AuditEvent(nil), a.events...)
}

func (a *auditRecorder) count(action string) int {
	n := 0
	for _, ev := range a.all() {
		if ev.Action == action {
			n++
		}
	}
	return n
}

type harness struct {
	t      *testing.T
	pool   *pgxpool.Pool
	svc    *configsvc.Service
	audit  *auditRecorder
	tenant string
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// testDatabase creates a fresh migrated database for the test.
func testDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return testutil.Pool(t)
}

func newService(pool *pgxpool.Pool, audit ports.AuditSink) *configsvc.Service {
	return configsvc.New(configsvc.Deps{Pool: pool, Audit: audit, Log: testLogger()})
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	pool := testutil.Pool(t)
	audit := &auditRecorder{}
	svc := newService(pool, audit)
	t.Cleanup(svc.Close)
	h := &harness{t: t, pool: pool, svc: svc, audit: audit}
	h.tenant = h.createTenant("acme")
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
