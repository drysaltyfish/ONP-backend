package db

import (
	"github.com/jackc/pgx/v5"
)

// Collect drains rows into a slice, scanning each row through scan, and returns
// rows.Err() so callers never forget to check iteration errors. The caller still
// owns rows.Close(). A scan failure stops collection and returns no partial
// slice.
func Collect[T any](rows pgx.Rows, scan func(pgx.Rows) (T, error)) ([]T, error) {
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
