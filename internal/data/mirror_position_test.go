package data_test

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/link"
	"github.com/jackc/pgx/v5"
)

// mirrorBarrier parks every source-field creation in ValidateField, so all of
// them enter the transaction before any of them computes the position of its
// mirror field. That is the window the mirror path must serialize on: the same
// target table receiving the peer of several concurrent creations.
type mirrorBarrier struct {
	entered chan struct{}
	release chan struct{}
}

func (b *mirrorBarrier) hook(_ context.Context, _ pgx.Tx, _ data.Table, _ *data.Field, _ data.FieldInput) error {
	b.entered <- struct{}{}
	<-b.release
	return nil
}

// A mirror field is created on another table by attachPeerField. The peer
// table is not locked there today, so two concurrent bidirectional relations
// that mirror into the same table both read max(position) and allocate the same
// position; fields has no unique constraint on position, so the duplicate is
// silent and the display order stops being deterministic.
func TestConcurrentMirrorFieldsGetUniquePositions(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID, targetTable, _ := h.appTree(tenantID, alice, "Alpha")

	const sources = 6
	sourceTables := make([]string, 0, sources)
	for index := 0; index < sources; index++ {
		res := h.createTable(appID, tenantID, alice, "Src"+strconv.Itoa(index), nil)
		if res.status != http.StatusCreated {
			t.Fatalf("create source table %d: %d %s", index, res.status, res.raw)
		}
		sourceTables = append(sourceTables, res.str("id"))
	}

	// The production hook set of this data harness only carries the view hooks;
	// add the relation mirror hooks and the barrier.
	mirror := link.NewMirrorHooks()
	hooks := h.hooks
	hooks.FieldCreated = mirror.FieldCreated
	hooks.FieldDeleting = mirror.FieldDeleting
	hooks.FieldRestored = mirror.FieldRestored
	hooks.PurgeRelations = mirror.PurgeRelations
	barrier := &mirrorBarrier{entered: make(chan struct{}, sources), release: make(chan struct{})}
	hooks.ValidateField = barrier.hook
	h.svc.SetHooks(hooks)

	statuses := make([]int, sources)
	var wg sync.WaitGroup
	for index, tableID := range sourceTables {
		wg.Add(1)
		go func(index int, tableID string) {
			defer wg.Done()
			res := h.createField(tableID, tenantID, alice, map[string]any{
				"name": "rel", "type": "duplex_link",
				"property": map[string]any{"target_table_id": targetTable},
			})
			statuses[index] = res.status
		}(index, tableID)
	}
	for index := 0; index < sources; index++ {
		<-barrier.entered
	}
	close(barrier.release)
	wg.Wait()
	for index, status := range statuses {
		if status != http.StatusCreated {
			t.Fatalf("duplex field %d = %d", index, status)
		}
	}

	var total, distinct int
	if err := h.pool.QueryRow(context.Background(),
		"SELECT count(*), count(DISTINCT position) FROM fields WHERE table_id=$1", targetTable).Scan(&total, &distinct); err != nil {
		t.Fatalf("count positions: %v", err)
	}
	if total != distinct {
		t.Fatalf("%d mirror fields share %d distinct positions in the target table", total, distinct)
	}
}
