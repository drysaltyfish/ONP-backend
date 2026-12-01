package records

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// DefaultBulkBatch is how many rows a bulk write creates between checkpoints.
	// It bounds the work a cancelled import can still do before it notices.
	DefaultBulkBatch = 500
	// DefaultBulkLockTimeout bounds how long a bulk write waits for the table
	// row lock before it gives up. The write holds that lock until commit, so a
	// second import of the same table would otherwise queue behind the first one
	// for as long as it runs (ticket 26, item 1).
	DefaultBulkLockTimeout = 5 * time.Second
	// DefaultBulkStatementTimeout bounds one statement of the bulk transaction.
	// It is a per-statement guard, not a bound on the whole import: the
	// transaction is bounded by its checkpoints, which is how a cancelled job is
	// noticed every DefaultBulkBatch rows.
	DefaultBulkStatementTimeout = 2 * time.Minute
	// bulkDeadlockRetries is how many times a transaction killed by a deadlock is
	// replayed. A deadlock victim rolled back completely, so replaying it is
	// safe; the retry is bounded so a persistent deadlock still answers.
	bulkDeadlockRetries = 2
)

// PostgreSQL error codes of the transient failures a bulk write retries or
// reports instead of turning into internal.error.
const (
	pgLockNotAvailable = "55P03"
	pgDeadlockDetected = "40P01"
	pgQueryCanceled    = "57014"
)

// WriteScope is one resolved write context of a table: the active table, its
// active fields, the caller's effective authorization (row predicate and
// writable field set) and the subject it was resolved for. A bulk write
// (import, table-level restore) resolves it once at submission time to reject
// an impossible request before any work is queued.
type WriteScope struct {
	Table  data.Table
	Fields []data.Field
	Desc   policy.Description
	Sub    policy.Subject
}

// WriteScope resolves the write context of one table for record:create. It is
// the write-side twin of ReadScope and answers exactly what a bulk write needs
// before it opens a transaction: which fields exist, which of them the caller
// may write and which rows the caller may touch.
func (s *Service) WriteScope(ctx context.Context, tableID string) (WriteScope, error) {
	sub, table, set, desc, err := s.writeContext(ctx, tableID, policy.PermRecordCreate)
	if err != nil {
		return WriteScope{}, err
	}
	return WriteScope{Table: table, Fields: set.list, Desc: desc, Sub: sub}, nil
}

// BulkCreateInput is one bulk create: a stream of rows that commit together.
// The rows are read lazily, so the caller never holds the whole input in memory
// and a cancelled write stops at the next checkpoint instead of after the last
// row.
type BulkCreateInput struct {
	// Rows yields the next row to create and reports false when the input is
	// exhausted. An error aborts the whole write.
	Rows func() (map[string]any, bool, error)
	// Reason names the bulk write in the summary event (import, restore). It is
	// stored nowhere: it only labels the one broadcast frame.
	Reason string
	// Checkpoint is called after every batch of rows and once at the end. Its
	// error aborts the write and rolls the whole transaction back, which is how
	// a cancelled import stops without leaving rows behind. A nil checkpoint is
	// allowed.
	Checkpoint func(done int) error
	// BatchSize is the number of rows between checkpoints; zero uses
	// DefaultBulkBatch.
	BatchSize int
	// LockTimeout bounds the wait for the table row lock; zero uses
	// DefaultBulkLockTimeout. A timeout is reported as 409 records.table_busy.
	LockTimeout time.Duration
	// StatementTimeout bounds one statement of the transaction; zero uses
	// DefaultBulkStatementTimeout. A timeout is reported as 503
	// records.write_timeout.
	StatementTimeout time.Duration
	// Audit is one extra audit entry the caller needs inside the same
	// transaction as the rows. A bulk write's own record entries are
	// suppressed, so the caller's summary entry (import.succeed) is the audit
	// fact that the rows were written; it must commit with them or not at all.
	Audit *ports.AuditEvent
}

// BulkCreateResult is the outcome of one committed bulk create.
type BulkCreateResult struct {
	// Created is the number of records the write inserted.
	Created int
	// SeqFrom and SeqTo are the first and last table sequence the write
	// allocated. Both are zero when the input produced no operation.
	SeqFrom int64
	SeqTo   int64
}

// BulkCreate creates every row of one stream in a single transaction: the rows
// commit together or not at all. It reuses the single record write path for
// validation, unique values, the row scope, the sequence block and the
// operations log, and differs from a batch in exactly two ways:
//
//   - the operations are inserted as suppressed, because a subscriber that
//     received a summary frame reloads the table instead of replaying ten
//     thousand cells;
//   - the per-record audit entry is not written, because the operations log is
//     the record-level history and the caller audits the bulk write itself.
//
// The caller is responsible for the summary event; BulkCreate only reports the
// sequence range it allocated.
func (s *Service) BulkCreate(ctx context.Context, tableID string, in BulkCreateInput) (BulkCreateResult, error) {
	if in.Rows == nil {
		return BulkCreateResult{}, errValidation("rows are required", []map[string]any{
			fieldDiagnostic("rows", "at least one row is required"),
		})
	}
	sub, table, definitions, desc, err := s.writeContext(ctx, tableID, policy.PermRecordCreate)
	if err != nil {
		return BulkCreateResult{}, err
	}
	// Both preparations use the pool, so they run before the transaction takes
	// the table row lock (see runWrite).
	check, err := s.prepareFieldValues(ctx, table, definitions.list)
	if err != nil {
		return BulkCreateResult{}, err
	}
	relations, err := s.prepareRelations(ctx, table, definitions.list)
	if err != nil {
		return BulkCreateResult{}, err
	}
	batch := in.BatchSize
	if batch <= 0 {
		batch = DefaultBulkBatch
	}
	lockTimeout := in.LockTimeout
	if lockTimeout <= 0 {
		lockTimeout = DefaultBulkLockTimeout
	}
	statementTimeout := in.StatementTimeout
	if statementTimeout <= 0 {
		statementTimeout = DefaultBulkStatementTimeout
	}
	var out BulkCreateResult
	// The session is kept outside the transaction closure so the summary frame
	// can be published after the commit, exactly like the per-cell broadcast of
	// an ordinary write.
	var sess *writeSession
	var txErr error
	for attempt := 0; ; attempt++ {
		txErr = db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
			if err := setBulkTimeouts(ctx, tx, statementTimeout); err != nil {
				return err
			}
			locked, err := s.lockTable(ctx, tx, sub.TenantID, tableID, lockTimeout)
			if err != nil {
				return err
			}
			fields, err := s.tables.FieldsForTable(ctx, tx, locked.ID)
			if err != nil {
				return err
			}
			writable := make(map[string]struct{}, len(desc.WritableFields))
			for _, fieldID := range desc.WritableFields {
				writable[fieldID] = struct{}{}
			}
			sess = &writeSession{
				s: s, tx: tx, q: tx, table: locked, set: newFieldSet(fields), sub: sub, desc: desc,
				now: s.now(), requestID: reqctx.RequestID(ctx), writable: writable,
				fieldCheck: check, relations: relations,
				summary: &TableChangedEvent{TableID: locked.ID, Reason: in.Reason},
			}
			index := 0
			for {
				row, ok, err := in.Rows()
				if err != nil {
					return err
				}
				if !ok {
					break
				}
				index++
				if _, err := sess.createOne(ctx, row); err != nil {
					return errBulkRow(index, err)
				}
				if index%batch == 0 {
					if err := checkpoint(in.Checkpoint, index); err != nil {
						return err
					}
				}
			}
			if index == 0 {
				return errValidation("the import contains no row", []map[string]any{
					fieldDiagnostic("file", "at least one data row is required"),
				})
			}
			if err := checkpoint(in.Checkpoint, index); err != nil {
				return err
			}
			if in.Audit != nil {
				sess.audits = append(sess.audits, *in.Audit)
			}
			sess.summary.RecordsChanged = index
			if err := sess.commit(ctx); err != nil {
				return err
			}
			out = BulkCreateResult{Created: index, SeqFrom: sess.seqFrom, SeqTo: sess.seqTo}
			return nil
		})
		if !isDeadlock(txErr) || attempt >= bulkDeadlockRetries {
			break
		}
	}
	txErr = bulkTxError(ctx, txErr)
	if _, err := db.One("record", Record{}, txErr); err != nil {
		return BulkCreateResult{}, err
	}
	sess.publishSummary(ctx)
	return out, nil
}

// setBulkTimeouts applies the transaction-local statement bound of one bulk
// write. The bound is transaction-local because pool connections are shared: a
// session-level setting would leak into the next request.
func setBulkTimeouts(ctx context.Context, tx pgx.Tx, statementTimeout time.Duration) error {
	_, err := tx.Exec(ctx, "SELECT set_config('statement_timeout', $1, true)", milliseconds(statementTimeout))
	return err
}

// lockTable takes the table row lock that a bulk write holds until commit, with
// a bounded wait: a second write of the same table must answer instead of
// queueing behind the first one for the whole import. The bound runs on the
// writer's clock because a server-side lock_timeout reaches this slice already
// wrapped as internal.error, which would hide a conflict behind a 500.
func (s *Service) lockTable(ctx context.Context, tx pgx.Tx, tenantID, tableID string, wait time.Duration) (data.Table, error) {
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	locked, err := s.tables.LockTable(waitCtx, tx, tenantID, tableID)
	if err != nil {
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return data.Table{}, errTableBusy()
		}
		return data.Table{}, err
	}
	return locked, nil
}

// milliseconds renders one duration for a PostgreSQL GUC.
func milliseconds(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) + "ms" }

// isDeadlock reports whether err is the deadlock victim of a transaction.
func isDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgDeadlockDetected
}

// bulkTxError maps the transient database failures of a bulk write onto the API
// codes its job reports: a lock that could not be taken in time is a conflict
// the caller can retry, and a statement timeout is an unavailable write. A
// cancelled caller keeps its cancellation (the import slice tells cancel from
// fail by the context), and typed errors pass through unchanged.
func bulkTxError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if _, ok := errs.As(err); ok {
		return err
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.Code {
	case pgLockNotAvailable, pgDeadlockDetected:
		return errs.Conflict("records.table_busy", "the table is being written by another request; retry later")
	case pgQueryCanceled:
		return errs.New("records.write_timeout", http.StatusServiceUnavailable, "the bulk write exceeded its statement timeout")
	default:
		return err
	}
}

// BulkValidateInput is one bulk dry run: every row is checked exactly like a
// create would check it, and nothing is written.
type BulkValidateInput struct {
	// Rows yields the next row to check; false means the input is exhausted.
	Rows func() (map[string]any, bool, error)
	// OnInvalid receives every rejected row with the error the real write would
	// have returned. It may be nil when the caller only needs the counts.
	OnInvalid func(index int, err error)
	// Checkpoint is called after every batch of rows and once at the end; its
	// error aborts the dry run.
	Checkpoint func(done int) error
	// BatchSize is the number of rows between checkpoints; zero uses
	// DefaultBulkBatch.
	BatchSize int
}

// BulkValidateResult is the outcome of one bulk dry run.
type BulkValidateResult struct {
	// Checked is the number of rows inspected.
	Checked int
	// Invalid is the number of rows the real write would reject.
	Invalid int
}

// BulkValidate is the dry run of a bulk create. It runs every row through the
// same writeRecord the real write runs, in ModePreview: the same normalization,
// the same required fields, the same database-backed value check, the same row
// predicate, the same unique check and the same record-count limit, with
// nothing written. A row the dry run accepts is a row the create accepts, which
// is what makes the report an answer an operator can act on.
func (s *Service) BulkValidate(ctx context.Context, tableID string, in BulkValidateInput) (BulkValidateResult, error) {
	if in.Rows == nil {
		return BulkValidateResult{}, errValidation("rows are required", []map[string]any{
			fieldDiagnostic("rows", "at least one row is required"),
		})
	}
	sess, err := s.previewSession(ctx, tableID, policy.PermRecordCreate)
	if err != nil {
		return BulkValidateResult{}, err
	}
	batch := in.BatchSize
	if batch <= 0 {
		batch = DefaultBulkBatch
	}
	var out BulkValidateResult
	for {
		row, ok, err := in.Rows()
		if err != nil {
			return out, err
		}
		if !ok {
			break
		}
		out.Checked++
		if _, err := sess.apply(ctx, writeRequest{Mode: ModePreview, Values: row}); err != nil {
			out.Invalid++
			if in.OnInvalid != nil {
				in.OnInvalid(out.Checked, err)
			}
		}
		if out.Checked%batch == 0 {
			if err := checkpoint(in.Checkpoint, out.Checked); err != nil {
				return out, err
			}
		}
	}
	// An input whose every row the caller rejected before it reached the write
	// path is not an empty input: the caller reports those rows itself, so the
	// dry run only fails when nothing was handed to it at all.
	if out.Checked == 0 && in.OnInvalid == nil {
		return out, errValidation("the import contains no row", []map[string]any{
			fieldDiagnostic("file", "at least one data row is required"),
		})
	}
	if err := checkpoint(in.Checkpoint, out.Checked); err != nil {
		return out, err
	}
	return out, nil
}

// checkpoint runs one checkpoint callback when the caller supplied one.
func checkpoint(fn func(done int) error, done int) error {
	if fn == nil {
		return nil
	}
	return fn(done)
}

// errBulkRow wraps a row rejection with its one-based row number. The row
// number is part of the message because that is what an operator reads in the
// job error; the details keep the field diagnostics the report renders.
func errBulkRow(index int, cause error) *errs.Error {
	code, status, message, details := "validation.invalid", http.StatusUnprocessableEntity, "row rejected", map[string]any{}
	if typed, ok := errs.As(cause); ok {
		code, status, message = typed.Code, typed.Status, typed.Message
		for key, value := range typed.Details {
			details[key] = value
		}
	}
	details["row"] = index
	out := errs.New(code, status, "row "+strconv.Itoa(index)+": "+message)
	out.Details = details
	return out
}
