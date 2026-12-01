package data_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/jackc/pgx/v5"
)

// quotaBarrier blocks the creation of one named table inside its transaction,
// after the quota decision and before the commit. A concurrent creation either
// runs during that window (the count-then-insert shape the quota must not
// allow) or waits for the same admission lock until the blocked one commits.
type quotaBarrier struct {
	name    string // the table whose transaction parks
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *quotaBarrier) hook(_ context.Context, _ pgx.Tx, table data.Table, _ *data.Field, _ data.FieldInput) error {
	if table.Name != b.name {
		return nil
	}
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return nil
}

// The tenant limit is an admission decision: it may not be crossed by two
// concurrent creations where one already inserted but has not committed yet.
// The fixture starts with one table and limit.table_count=2, parks the first
// creation inside its transaction and starts a second one: the second must
// wait for the first to commit and then receive 409, not count the old value
// and create a third table.
func TestConcurrentTableCreationKeepsTheQuota(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID, _, _ := h.appTree(tenantID, alice, "Alpha") // one table already
	h.setTenantLimits(t, tenantID, map[string]int{"limit.table_count": 2})

	barrier := &quotaBarrier{name: "RaceA", entered: make(chan struct{}), release: make(chan struct{})}
	hooks := h.hooks
	hooks.ValidateField = barrier.hook
	h.svc.SetHooks(hooks)

	fields := []map[string]any{{"name": "note", "type": "text"}}
	first := make(chan int, 1)
	go func() { first <- h.createTable(appID, tenantID, alice, "RaceA", fields).status }()
	<-barrier.entered

	second := make(chan int, 1)
	go func() { second <- h.createTable(appID, tenantID, alice, "RaceB", fields).status }()

	secondStatus := 0
	select {
	case secondStatus = <-second:
		// Not serialized: the second creation ran while the first was mid-transaction.
	case <-time.After(3 * time.Second):
		// Serialized: it is waiting for the admission lock of the tenant.
	}
	close(barrier.release)
	firstStatus := <-first
	if secondStatus == 0 {
		secondStatus = <-second
	}

	if firstStatus != http.StatusCreated || secondStatus != http.StatusConflict {
		t.Fatalf("first = %d, second = %d, want 201/409", firstStatus, secondStatus)
	}
	if got := h.countRows(t, "SELECT count(*) FROM tables WHERE tenant_id=$1 AND deleted_at IS NULL", tenantID); got != 2 {
		t.Fatalf("active tables = %d, want 2 (limit.table_count)", got)
	}
}
