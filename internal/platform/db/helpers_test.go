package db_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var errScan = errors.New("scan failed")

func TestOneNilErrorReturnsValue(t *testing.T) {
	got, err := db.One("table", 42, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 42 {
		t.Fatalf("value = %d, want 42", got)
	}
}

func TestOnePassesTypedErrorThrough(t *testing.T) {
	conflict := errs.Conflict("role.name_taken", "name taken")
	cases := map[string]error{
		"direct":  conflict,
		"wrapped": fmt.Errorf("create role: %w", conflict),
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := db.One("role", 0, in)
			apiErr, ok := errs.As(err)
			if !ok {
				t.Fatalf("error = %v, want *errs.Error", err)
			}
			if apiErr.Code != "role.name_taken" || apiErr.Status != 409 {
				t.Fatalf("code/status = %q/%d, want role.name_taken/409", apiErr.Code, apiErr.Status)
			}
			if apiErr != conflict {
				t.Fatalf("typed error was not passed through unchanged")
			}
		})
	}
}

func TestOneMapsNoRowsToNotFound(t *testing.T) {
	cases := map[string]error{
		"direct":  pgx.ErrNoRows,
		"wrapped": fmt.Errorf("query row: %w", pgx.ErrNoRows),
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := db.One("table", 0, in)
			apiErr, ok := errs.As(err)
			if !ok {
				t.Fatalf("error = %v, want *errs.Error", err)
			}
			if apiErr.Code != "resource.not_found" || apiErr.Status != 404 {
				t.Fatalf("code/status = %q/%d, want resource.not_found/404", apiErr.Code, apiErr.Status)
			}
			if apiErr.Message != "table not found" {
				t.Fatalf("message = %q, want %q", apiErr.Message, "table not found")
			}
		})
	}
}

func TestOneMapsOtherErrorsToInternal(t *testing.T) {
	_, err := db.One("table", 0, errors.New("connection reset"))
	apiErr, ok := errs.As(err)
	if !ok {
		t.Fatalf("error = %v, want *errs.Error", err)
	}
	if apiErr.Code != "internal.error" || apiErr.Status != 500 {
		t.Fatalf("code/status = %q/%d, want internal.error/500", apiErr.Code, apiErr.Status)
	}
}

// A value-free read has no single row to fold, so it must never borrow the
// 404 of a single-row read: the classifier answers "what is this error" and
// the caller keeps its own value.
func TestClassifyAnswersWithoutAValue(t *testing.T) {
	cases := []struct {
		name       string
		in         error
		wantCode   string
		wantStatus int
	}{
		{"generic failure", errors.New("connection reset"), "internal.error", http.StatusInternalServerError},
		{"no rows on a set read", pgx.ErrNoRows, "internal.error", http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apiErr, ok := errs.As(db.Classify(tc.in))
			if !ok {
				t.Fatalf("Classify(%v) = %v, want *errs.Error", tc.in, db.Classify(tc.in))
			}
			if apiErr.Code != tc.wantCode || apiErr.Status != tc.wantStatus {
				t.Fatalf("code/status = %q/%d, want %q/%d", apiErr.Code, apiErr.Status, tc.wantCode, tc.wantStatus)
			}
		})
	}
}

func TestClassifyIsNoOpForNil(t *testing.T) {
	if err := db.Classify(nil); err != nil {
		t.Fatalf("Classify(nil) = %v, want nil", err)
	}
}

func TestClassifyPassesTypedErrorThrough(t *testing.T) {
	conflict := errs.Conflict("role.name_taken", "name taken")
	got := db.Classify(fmt.Errorf("create role: %w", conflict))
	if !errors.Is(got, conflict) {
		t.Fatalf("Classify = %v, want the typed error unchanged", got)
	}
}

func TestUniqueViolation(t *testing.T) {
	unique := &pgconn.PgError{Code: "23505", ConstraintName: "views_table_name_key"}
	cases := []struct {
		name       string
		err        error
		constraint string
		ok         bool
	}{
		{"unique", unique, "views_table_name_key", true},
		{"wrapped unique", fmt.Errorf("insert view: %w", unique), "views_table_name_key", true},
		{"foreign key", &pgconn.PgError{Code: "23503", ConstraintName: "views_app_id_fkey"}, "", false},
		{"plain error", errors.New("boom"), "", false},
		{"nil", nil, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			constraint, ok := db.UniqueViolation(tc.err)
			if ok != tc.ok || constraint != tc.constraint {
				t.Fatalf("UniqueViolation = (%q, %v), want (%q, %v)", constraint, ok, tc.constraint, tc.ok)
			}
		})
	}
}

// fakeRows is a minimal pgx.Rows that yields integer columns.
type fakeRows struct {
	values    []int
	pos       int
	err       error
	scanErrAt int
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return r.err }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) RawValues() [][]byte                          { return nil }
func (r *fakeRows) Conn() *pgx.Conn                              { return nil }

func (r *fakeRows) Next() bool {
	if r.pos >= len(r.values) {
		return false
	}
	r.pos++
	return true
}

func (r *fakeRows) Scan(dest ...any) error {
	if r.scanErrAt > 0 && r.pos == r.scanErrAt {
		return errScan
	}
	if len(dest) != 1 {
		return fmt.Errorf("scan: want 1 destination, got %d", len(dest))
	}
	p, ok := dest[0].(*int)
	if !ok {
		return fmt.Errorf("scan: destination is not *int")
	}
	*p = r.values[r.pos-1]
	return nil
}

func (r *fakeRows) Values() ([]any, error) {
	if r.pos == 0 {
		return nil, errors.New("no current row")
	}
	return []any{r.values[r.pos-1]}, nil
}

func scanInt(rows pgx.Rows) (int, error) {
	var n int
	err := rows.Scan(&n)
	return n, err
}

func TestCollectReadsEveryRow(t *testing.T) {
	got, err := db.Collect(&fakeRows{values: []int{3, 5, 8}}, scanInt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 3 || got[0] != 3 || got[1] != 5 || got[2] != 8 {
		t.Fatalf("values = %v, want [3 5 8]", got)
	}
}

func TestCollectReturnsScanError(t *testing.T) {
	got, err := db.Collect(&fakeRows{values: []int{1, 2, 3}, scanErrAt: 2}, scanInt)
	if !errors.Is(err, errScan) {
		t.Fatalf("error = %v, want %v", err, errScan)
	}
	if len(got) != 0 {
		t.Fatalf("values = %v, want none after a scan failure", got)
	}
}

func TestCollectReturnsRowsError(t *testing.T) {
	rowsErr := errors.New("connection lost")
	_, err := db.Collect(&fakeRows{values: []int{1}, err: rowsErr}, scanInt)
	if !errors.Is(err, rowsErr) {
		t.Fatalf("error = %v, want %v", err, rowsErr)
	}
}

func TestInTxCommits(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	mustExec(t, ctx, pool, `CREATE TABLE in_tx_commit (id int PRIMARY KEY)`)
	err := db.InTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO in_tx_commit VALUES (1)`)
		return err
	})
	if err != nil {
		t.Fatalf("InTx: %v", err)
	}
	if n := countRows(t, ctx, pool, "in_tx_commit"); n != 1 {
		t.Fatalf("rows = %d, want 1 after commit", n)
	}
}

func TestInTxRollsBackOnError(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	mustExec(t, ctx, pool, `CREATE TABLE in_tx_error (id int PRIMARY KEY)`)
	sentinel := errors.New("business failure")
	err := db.InTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO in_tx_error VALUES (1)`); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want %v", err, sentinel)
	}
	if n := countRows(t, ctx, pool, "in_tx_error"); n != 0 {
		t.Fatalf("rows = %d, want 0 after rollback", n)
	}
}

func TestInTxRollsBackAndRepanics(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	mustExec(t, ctx, pool, `CREATE TABLE in_tx_panic (id int PRIMARY KEY)`)
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("panic did not propagate out of InTx")
			} else if r != "boom" {
				t.Fatalf("panic = %v, want boom", r)
			}
		}()
		_ = db.InTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `INSERT INTO in_tx_panic VALUES (1)`); err != nil {
				t.Errorf("insert: %v", err)
			}
			panic("boom")
		})
	}()
	if n := countRows(t, ctx, pool, "in_tx_panic"); n != 0 {
		t.Fatalf("rows = %d, want 0 after panic rollback", n)
	}
}

func mustExec(t *testing.T, ctx context.Context, pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, sql string) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func countRows(t *testing.T, ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, table string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}
