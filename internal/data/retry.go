package data

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// createFieldAttempts bounds the deadlock retry of CreateField. One retry is
// enough: by then PostgreSQL has aborted the cycle by aborting one of the two
// transactions, so the retry takes the two table locks in a clean order.
const createFieldAttempts = 2

// isDeadlock reports whether err is PostgreSQL's deadlock_detected (SQLSTATE
// 40P01).
func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == "40P01"
}
