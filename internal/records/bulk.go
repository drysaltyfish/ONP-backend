package records

import (
	"context"
	"net/http"
	"strconv"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
)

// DefaultBulkBatch is how many rows a bulk write creates between checkpoints.
// It bounds the work a cancelled import can still do before it notices.
const DefaultBulkBatch = 500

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
	var out BulkCreateResult
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		locked, err := s.tables.LockTable(ctx, tx, sub.TenantID, tableID)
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
		sess := &writeSession{
			s: s, tx: tx, table: locked, set: newFieldSet(fields), sub: sub, desc: desc,
			now: s.now(), requestID: reqctx.RequestID(ctx), writable: writable,
			fieldCheck: check, relations: relations, bulk: true,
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
		if err := sess.commit(ctx); err != nil {
			return err
		}
		out = BulkCreateResult{Created: index, SeqFrom: sess.seqFrom, SeqTo: sess.seqTo}
		return nil
	})
	if _, err := db.One("record", Record{}, txErr); err != nil {
		return BulkCreateResult{}, err
	}
	s.publishTableChanged(ctx, TableChanged{
		TenantID: table.TenantID, TableID: table.ID, Reason: in.Reason, RecordsChanged: out.Created,
		SeqFrom: out.SeqFrom, SeqTo: out.SeqTo, ActorID: sub.UserID, At: s.now(),
	})
	return out, nil
}

// publishTableChanged delivers the summary frame of a committed bulk write. A
// failure never rolls the committed rows back: the client catches up through
// resume, exactly like a failed per-operation broadcast.
func (s *Service) publishTableChanged(ctx context.Context, ev TableChanged) {
	publisher, ok := s.publisher.(TableChangedPublisher)
	if !ok || ev.RecordsChanged == 0 {
		return
	}
	bctx := context.WithoutCancel(ctx)
	if err := publisher.PublishTableChanged(bctx, ev); err != nil {
		s.log.ErrorContext(bctx, "bulk write summary frame was not broadcast",
			"table_id", ev.TableID, "seq_from", ev.SeqFrom, "seq_to", ev.SeqTo, "error", err)
		s.alert.Emit(bctx, ports.AlertEvent{
			TenantID: ev.TenantID, Level: "error", Source: "records.bulk_broadcast",
			Summary: "a bulk write was committed but its summary frame was not broadcast",
			Context: map[string]any{
				"table_id": ev.TableID, "seq_from": ev.SeqFrom, "seq_to": ev.SeqTo,
			},
		})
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

// BulkValidate is the dry run of a bulk create. It resolves the write context
// once and then applies the same normalizer, the same database-backed value
// check, the same row predicate and the same unique check the real write
// applies, without opening a write transaction and without writing anything.
func (s *Service) BulkValidate(ctx context.Context, tableID string, in BulkValidateInput) (BulkValidateResult, error) {
	if in.Rows == nil {
		return BulkValidateResult{}, errValidation("rows are required", []map[string]any{
			fieldDiagnostic("rows", "at least one row is required"),
		})
	}
	sub, table, definitions, desc, err := s.writeContext(ctx, tableID, policy.PermRecordCreate)
	if err != nil {
		return BulkValidateResult{}, err
	}
	check, err := s.prepareFieldValues(ctx, table, definitions.list)
	if err != nil {
		return BulkValidateResult{}, err
	}
	writable := make(map[string]struct{}, len(desc.WritableFields))
	for _, fieldID := range desc.WritableFields {
		writable[fieldID] = struct{}{}
	}
	normalizer := &normalizer{
		registry:  s.registry,
		set:       definitions,
		writable:  writable,
		textLimit: s.textLimit(sub.TenantID),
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
		if err := s.validateBulkRow(ctx, s.pool, sub, table, definitions, desc, normalizer, check, row); err != nil {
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

// validateBulkRow applies the create checks of one row outside a transaction
// and returns the first rejection the real write would hit. The order is the
// order of createOne: normalization, required fields, database-backed values,
// the row scope and the unique values.
func (s *Service) validateBulkRow(ctx context.Context, q db.Querier, sub policy.Subject, table data.Table, set fieldSet, desc policy.Description, n *normalizer, check FieldValueCheck, row map[string]any) error {
	normalized, err := n.normalize(ctx, q, sub.TenantID, row)
	if err != nil {
		return err
	}
	if len(normalized.ReadOnly) > 0 {
		return errReadOnlyField(sortedCopy(normalized.ReadOnly))
	}
	if len(normalized.Forbidden) > 0 {
		return errFieldForbidden(sortedCopy(normalized.Forbidden))
	}
	if len(normalized.Diagnostics) > 0 {
		return errValidation("record is invalid", normalized.Diagnostics)
	}
	if diags := checkRequired(set, normalized.Values, true); len(diags) > 0 {
		return errValidation("required fields are missing", diags)
	}
	// The row predicate reads the cells a create would store, including the
	// server-maintained ones. The auto number is the only one a dry run cannot
	// know, so a predicate on it is not evaluable here.
	cellData := make(map[string]any, len(normalized.Values)+4)
	for fieldID, value := range normalized.Values {
		cellData[fieldID] = value
	}
	preview := &writeSession{s: s, table: table, set: set, sub: sub, desc: desc, now: s.now()}
	preview.injectSystemValues(cellData, 0)
	if check != nil && len(normalized.Values) > 0 {
		if err := check.Validate(ctx, q, sub.TenantID, table.ID, normalized.Values); err != nil {
			return err
		}
	}
	if !matchesPredicate(s.registry, set.byID, cellData, desc.RowPredicate) {
		return errRowForbidden()
	}
	for _, fieldID := range sortedKeys(normalized.Values) {
		field, known := set.byID[fieldID]
		if !known || !field.Unique {
			continue
		}
		canonical, ok := data.CanonicalUniqueValue(s.registry, field, normalized.Values[fieldID])
		if !ok {
			continue
		}
		owner, err := uniqueRecordID(ctx, q, table.ID, field.ID, data.UniqueValueHash(canonical))
		if err != nil {
			return err
		}
		if owner != "" {
			return errDuplicateValue(field.ID, owner)
		}
	}
	return nil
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
