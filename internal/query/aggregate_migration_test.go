package query_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// TestAggregateGroupIndexMigrationCoversExistingFields runs migration 0012
// against a table that already has a group dimension. The migration runs before
// any field exists in the test database, so its field loop is otherwise never
// exercised: this test is what keeps the DDL honest.
func TestAggregateGroupIndexMigrationCoversExistingFields(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	field := h.addField(f.tenant, f.owner, f.table, data.FieldInput{
		Name: "stage", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "opt-a", Name: "A"}},
	})
	statement, err := os.ReadFile("../platform/db/migrations/0012_aggregate_indexes.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	// Applied twice: the migration must stay re-entrant for a deployment that
	// re-runs it by hand.
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := h.pool.Exec(context.Background(), string(statement)); err != nil {
			t.Fatalf("apply migration (attempt %d): %v", attempt, err)
		}
	}
	rows, err := h.pool.Query(context.Background(),
		"SELECT indexname FROM pg_indexes WHERE tablename='records' AND indexname LIKE 'gidx_%'")
	if err != nil {
		t.Fatalf("list indexes: %v", err)
	}
	defer rows.Close()
	created := make([]string, 0, 1)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan index name: %v", err)
		}
		created = append(created, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("index rows: %v", err)
	}
	if len(created) != 1 {
		t.Fatalf("group indexes = %v, want exactly the one of the group dimension", created)
	}
	if !strings.Contains(created[0], strings.ToLower(field.ID)) {
		t.Fatalf("index %q does not name field %s", created[0], field.ID)
	}
}
