package data

import (
	"errors"

	"github.com/jackc/pgx/v5"
)

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// nullText renders an optional string as a database argument.
func nullText(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}
