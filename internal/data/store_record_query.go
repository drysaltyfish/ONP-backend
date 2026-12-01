package data

import (
	"context"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

// recordsWithFieldActive reads the stored values of one field for the active
// records only; the unique helper table only covers rows that are visible.
func recordsWithFieldActive(ctx context.Context, q db.Querier, tableID, fieldID string) ([]recordValue, error) {
	rows, err := q.Query(ctx, "SELECT id, (data->$2)::text FROM records "+
		"WHERE table_id=$1 AND data ? $2 AND deleted_at IS NULL ORDER BY id", tableID, fieldID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return db.Collect(rows, func(r pgx.Rows) (recordValue, error) {
		var value recordValue
		err := r.Scan(&value.RecordID, &value.Raw)
		return value, err
	})
}
