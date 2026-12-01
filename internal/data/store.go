package data

import (
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// uniqueConstraint reports the violated unique index of a database error.
func uniqueConstraint(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return "", false
	}
	if pgErr.Code != "23505" {
		return "", false
	}
	return pgErr.ConstraintName, true
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// nullText renders an optional string as a database argument.
func nullText(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}
