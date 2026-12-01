package search_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

// fieldRestoreRows is more than one page of a field rebuild, so the paging loop
// of the field restore hook runs more than once.
const fieldRestoreRows = 1200

// TestFieldRestoreIndexesEveryPage keeps the data-model field restore hook both
// bounded and complete: the hook pages through the records of the table instead
// of reading the whole column into memory, and every page still ends up indexed
// (a cleared cell leaves no row).
func TestFieldRestoreIndexesEveryPage(t *testing.T) {
	h := newHarness(t)
	// The fixture seeds records straight into the table, as the volume and
	// benchmark fixtures do: the hook derives the index from records.data, which
	// is what a restored field definition brings back.
	seed := `INSERT INTO records (id, tenant_id, table_id, data, version, created_at, updated_at)
		SELECT 'R' || lpad(i::text, 25, '0'), $1, $2,
			jsonb_build_object($3::text, 'row-' || i,
				$4::text, CASE WHEN i % 400 = 0 THEN '' WHEN i = 1100 THEN '压哨词条' ELSE '流程说明' END),
			1, now(), now()
		FROM generate_series(1, 1200) AS i`
	if _, err := h.pool.Exec(context.Background(), seed, h.tenant, h.table, h.title, h.notes); err != nil {
		t.Fatalf("seed %d records: %v", fieldRestoreRows, err)
	}
	// A dropped field definition takes its index rows with it.
	if _, err := h.pool.Exec(context.Background(),
		"DELETE FROM record_search WHERE table_id=$1 AND field_id=$2", h.table, h.notes); err != nil {
		t.Fatalf("drop the rows of the field: %v", err)
	}

	restored := data.Field{ID: h.notes, Type: fieldtype.Text}
	err := db.InTx(context.Background(), h.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return h.stack.Runtime.Search.FieldRestored(context.Background(), tx, data.Table{ID: h.table}, restored)
	})
	if err != nil {
		t.Fatalf("restore the field index: %v", err)
	}

	// The tail record lies past the first page, so finding it proves the loop did
	// not stop at the first batch.
	tail := fmt.Sprintf("R%025d", 1100)
	res := h.search("压哨词条", h.admin)
	if res.status != http.StatusOK {
		t.Fatalf("search after the field restore = %d %s", res.status, res.raw)
	}
	if ids := recordIDs(res); len(ids) != 1 || ids[0] != tail {
		t.Fatalf("the tail record of the restore = %v, want %s: %s", ids, tail, res.raw)
	}

	// Every non empty cell came back and the cleared ones stayed out.
	var rows int
	if err := h.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM record_search WHERE table_id=$1 AND field_id=$2", h.table, h.notes).Scan(&rows); err != nil {
		t.Fatalf("count the restored rows: %v", err)
	}
	if want := fieldRestoreRows - 3; rows != want {
		t.Fatalf("the field restore wrote %d rows, want %d", rows, want)
	}
}
