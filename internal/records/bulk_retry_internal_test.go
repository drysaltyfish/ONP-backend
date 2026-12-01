package records

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestBulkTxErrorNamesTheTransientFailures pins the mapping a job reports: a
// lock that could not be taken in time is a conflict the caller can retry, a
// statement timeout is an unavailable write, and a deadlock that survived the
// replay is the same conflict. None of them may collapse into internal.error.
func TestBulkTxErrorNamesTheTransientFailures(t *testing.T) {
	cases := []struct {
		name   string
		code   string
		status int
		want   string
	}{
		{name: "lock wait", code: pgLockNotAvailable, status: http.StatusConflict, want: "records.table_busy"},
		{name: "deadlock", code: pgDeadlockDetected, status: http.StatusConflict, want: "records.table_busy"},
		{name: "statement timeout", code: pgQueryCanceled, status: http.StatusServiceUnavailable, want: "records.write_timeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := bulkTxError(context.Background(), &pgconn.PgError{Code: tc.code})
			typed, ok := errs.As(err)
			if !ok {
				t.Fatalf("%s is %T, want a typed error", tc.name, err)
			}
			if typed.Code != tc.want || typed.Status != tc.status {
				t.Fatalf("%s = %d %s, want %d %s", tc.name, typed.Status, typed.Code, tc.status, tc.want)
			}
		})
	}
}

// TestBulkTxErrorKeepsTypedAndCancelledErrors keeps the two errors a caller
// already understands out of the transient mapping.
func TestBulkTxErrorKeepsTypedAndCancelledErrors(t *testing.T) {
	typed := errs.Conflict("record.version_conflict", "the record version does not match")
	if got := bulkTxError(context.Background(), typed); !errors.Is(got, typed) {
		t.Fatalf("a typed error was rewritten: %v", got)
	}
	plain := errors.New("connection reset")
	if got := bulkTxError(context.Background(), plain); !errors.Is(got, plain) {
		t.Fatalf("an untyped error was rewritten: %v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := bulkTxError(ctx, &pgconn.PgError{Code: pgQueryCanceled}); !errors.Is(got, context.Canceled) {
		t.Fatalf("a cancelled caller lost its cancellation: %v", got)
	}
}

// TestIsDeadlockOnlyMatchesDeadlockVictims keeps the replay from swallowing a
// lock timeout or an ordinary failure.
func TestIsDeadlockOnlyMatchesDeadlockVictims(t *testing.T) {
	if !isDeadlock(&pgconn.PgError{Code: pgDeadlockDetected}) {
		t.Fatal("a deadlock victim was not recognized")
	}
	if isDeadlock(&pgconn.PgError{Code: pgLockNotAvailable}) {
		t.Fatal("a lock timeout was mistaken for a deadlock")
	}
	if isDeadlock(errs.Internal(errors.New("boom"))) {
		t.Fatal("an internal error was mistaken for a deadlock")
	}
}
