package data_test

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/bitnp/onp-backend/internal/link"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Two bidirectional relations created at the same time take the two table locks
// in opposite order (A->B locks A then B, B->A locks B then A). The peer table
// is only known after the source table is already locked, so the order cannot be
// canonicalized; the pair must nevertheless both succeed. PostgreSQL reports
// deadlock_detected for one of them, and the retry must absorb it instead of
// returning 500 on a legitimate concurrent request.
func TestConcurrentOppositeDuplexRelationsBothSucceed(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID, firstTable, _ := h.appTree(tenantID, alice, "Alpha")
	second := h.createTable(appID, tenantID, alice, "Beta", nil)
	if second.status != http.StatusCreated {
		t.Fatalf("create second table: %d %s", second.status, second.raw)
	}
	secondTable := second.str("id")

	h.installMirrorHooks(t)

	barrier := &mirrorBarrier{entered: make(chan struct{}, 2), release: make(chan struct{})}
	hooks := h.hooks
	hooks.ValidateField = barrier.hook
	h.svc.SetHooks(hooks)

	targets := []struct {
		tableID, target string
	}{
		{firstTable, secondTable},
		{secondTable, firstTable},
	}
	statuses := make([]int, len(targets))
	bodies := make([]string, len(targets))
	var wg sync.WaitGroup
	for index, pair := range targets {
		wg.Add(1)
		go func(index int, tableID, target string) {
			defer wg.Done()
			res := h.createField(tableID, tenantID, alice, map[string]any{
				"name": "rel", "type": "duplex_link",
				"property": map[string]any{"target_table_id": target},
			})
			statuses[index] = res.status
			bodies[index] = string(res.raw)
		}(index, pair.tableID, pair.target)
	}
	<-barrier.entered
	<-barrier.entered
	close(barrier.release)
	wg.Wait()

	for index, status := range statuses {
		if status != http.StatusCreated {
			t.Fatalf("duplex relation %d = %d body=%s, want both sides created", index, status, bodies[index])
		}
	}
	for _, tableID := range []string{firstTable, secondTable} {
		assertUniquePositions(t, h.pool, tableID)
	}
}

// installMirrorHooks adds the relation hooks to the harness hook set (the data
// harness only installs the view hooks by default).
func (h *harness) installMirrorHooks(t *testing.T) {
	t.Helper()
	mirror := link.NewMirrorHooks()
	hooks := h.hooks
	hooks.FieldCreated = mirror.FieldCreated
	hooks.FieldDeleting = mirror.FieldDeleting
	hooks.FieldRestored = mirror.FieldRestored
	hooks.PurgeRelations = mirror.PurgeRelations
	h.hooks = hooks
	h.svc.SetHooks(hooks)
}

// assertUniquePositions checks that no two fields of one table share a position.
func assertUniquePositions(t *testing.T, pool *pgxpool.Pool, tableID string) {
	t.Helper()
	var total, distinct int
	if err := pool.QueryRow(context.Background(),
		"SELECT count(*), count(DISTINCT position) FROM fields WHERE table_id=$1", tableID).Scan(&total, &distinct); err != nil {
		t.Fatalf("count positions: %v", err)
	}
	if total != distinct {
		t.Fatalf("%d fields share %d distinct positions in table %s", total, distinct, tableID)
	}
}
