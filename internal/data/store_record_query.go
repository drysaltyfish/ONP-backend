package data

import (
	"context"

	"github.com/bitnp/onp-backend/internal/platform/db"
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
	var out []recordValue
	for rows.Next() {
		var value recordValue
		if err := rows.Scan(&value.RecordID, &value.Raw); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}
