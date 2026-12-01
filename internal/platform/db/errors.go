package db

import (
	"errors"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// One folds a single-row query result into an API result. A missing row becomes
// resource.not_found, a typed API error is passed through unchanged (forbidden,
// validation and conflict codes are business answers, not failures), and every
// other database error is classified by Classify.
func One[T any](resource string, v T, err error) (T, error) {
	if err != nil {
		var zero T
		if apiErr, ok := errs.As(err); ok {
			return zero, apiErr
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return zero, errs.NotFound(resource)
		}
		return zero, Classify(err)
	}
	return v, nil
}

// Classify answers "what is this error" without producing a value, so list
// reads, counts and DML results never have to borrow One's value parameter (and
// with it the 404 that only a single-row read may answer). A typed error passes
// through unchanged; everything else is internal.error carrying the cause.
func Classify(err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errs.As(err); ok {
		return apiErr
	}
	return errs.Internal(err)
}

// UniqueViolation reports the constraint name behind a PostgreSQL unique
// violation. Mapping a constraint to a business code stays in the slice: that
// is domain knowledge, not something the db package knows.
func UniqueViolation(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return "", false
	}
	if pgErr.Code != "23505" {
		return "", false
	}
	return pgErr.ConstraintName, true
}
