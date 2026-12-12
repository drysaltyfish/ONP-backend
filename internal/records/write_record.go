package records

import (
	"context"
	"reflect"
	"sort"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

// Mode is what a caller of the record write path chooses. The four record
// writes share one pipeline and differ only in the five decisions a mode
// answers: the version check, where the row predicate is evaluated, whether
// operations are stored, whether an audit entry is written and whether the
// write only computes its diff.
//
// The mode is the interface: a caller that picks one no longer has to know
// whether the entry it calls stores operations, when the row scope is
// evaluated or how a dry run differs from a real write.
type Mode int

const (
	// ModeStrict creates a record: no version, every required field checked.
	ModeStrict Mode = iota
	// ModeLWW updates a record or one of its cells: the optimistic lock is
	// checked (or the overwrite reported) and the conflict semantics apply.
	ModeLWW
	// ModeReplay restores a record to a point of its history: the target state is
	// written back as a new write. The caller has already checked that the
	// retained history can answer for every cell.
	ModeReplay
	// ModePreview is the dry run of any of the above: the diff is computed and
	// nothing is written.
	ModePreview
)

// cellWrite marks a request as a single-cell write: the REST cell endpoint and
// the collaboration channel. A cell write always appends an operation, even
// when it rewrites the current value, because the client operation it stands
// for has to stay visible in the log.
type cellWrite struct {
	FieldID string
	// ClientOpID is the idempotency key of the collaboration channel: a repeated
	// delivery replays the committed operation instead of writing again.
	ClientOpID string
	// StrictVersion makes a stale base version a 409 instead of an overwrite.
	StrictVersion bool
}

// writeRequest is the input of the single write function. Which fields a mode
// reads is fixed: an empty RecordID means create, Expected is the optimistic
// lock of ModeLWW, Replay names the point of a ModeReplay and Cell marks a
// one-cell write.
type writeRequest struct {
	Mode     Mode
	RecordID string
	Values   map[string]any
	Expected *int64
	Replay   *restorePoint
	Cell     *cellWrite
	Audit    *writeAudit
}

// writeAudit is the audit entry one write appends inside its transaction. The
// action name and the shape of the entry stay with the call site (a restore
// writes history.restore, a record write record.update), so the mode decides
// only whether an entry is written at all.
type writeAudit struct {
	Action string
	Before func(writeResult) any
	After  func(writeResult) any
}

// writeResult is what one write did: the resulting record, the cells it really
// changed with the values they held before, the warnings of a replay and the
// outcome of a cell write. A preview returns the same shape with nothing
// written, which is what makes a dry run answer with the write's own diff.
type writeResult struct {
	Record      Record
	OldVersion  int64
	Changed     map[string]any
	Previous    map[string]any
	Warnings    []RestoreWarning
	Created     bool
	Overwritten bool
	// Duplicate is the committed operation a cell write replayed; the call wrote
	// nothing of its own.
	Duplicate *Operation
}

// apply is the one record write. The four public entry points (create, update,
// cell, replay) are thin wrappers that name their mode; the steps below run in
// a fixed order for all of them:
//
//  1. the idempotency record of a cell write, inside the transaction,
//  2. the target record and the version decision of the mode,
//  3. normalization and the required fields,
//  4. the cells this write really changes,
//  5. the database-backed field values,
//  6. relation derivation (the edge table is the source of truth),
//  7. the row predicate, on the values the write will store,
//  8. the unique values,
//  9. the row write and the derived search index,
//
// 10. one operation per changed cell and the audit entry.
//
// ModePreview stops after step 8 and returns the diff: it never inserts,
// updates, appends an operation or writes an audit entry.
func (sess *writeSession) apply(ctx context.Context, req writeRequest) (writeResult, error) {
	out := writeResult{}
	preview := req.Mode == ModePreview
	replaying := req.Mode == ModeReplay
	single := req.Cell
	creating := req.RecordID == ""

	// 1. A duplicated client operation replays the committed write. The lookup
	// runs inside the transaction, after the table row lock, so two deliveries of
	// one client operation are serialized by that lock and the second one finds
	// the first instead of colliding on the unique index of the operation log.
	if single != nil && single.ClientOpID != "" && !preview {
		previous, found, err := operationByClientOp(ctx, sess.q, sess.table.ID, sess.sub.UserID, single.ClientOpID)
		if err != nil {
			return out, err
		}
		if found {
			out.Duplicate = &previous
			return out, nil
		}
	}
	if single != nil {
		if err := sess.checkCellField(single.FieldID); err != nil {
			return out, err
		}
	}
	if req.Values == nil {
		return out, errValidation("data is required", []map[string]any{
			fieldDiagnostic("data", "data is required"),
		})
	}

	// 2. The target record and the version decision of the mode.
	var record Record
	if creating {
		if err := sess.s.checkRecordLimit(sess.table.TenantID, sess.table, sess.records+1); err != nil {
			return out, err
		}
	} else {
		target, err := sess.writeTarget(ctx, req.RecordID, preview)
		if err != nil {
			return out, err
		}
		record = target
		if err := checkWriteVersion(req, record); err != nil {
			return out, err
		}
	}

	// The point a replay writes for is also what its audit entry names.
	if replaying && req.Replay != nil {
		sess.restorePoint = req.Replay
	}

	// 3. Normalization and the required fields. A replay receives values its own
	// computation already normalized, and the required-field misses of a replay
	// are warnings of that computation rather than failures of the write.
	normalized := req.Values
	if !replaying {
		var err error
		normalized, err = sess.normalize(ctx, req.Values)
		if err != nil {
			return out, err
		}
		if diags := checkRequired(sess.set, normalized, creating); len(diags) > 0 {
			return out, errValidation("record is invalid", diags)
		}
	}

	// 4. The cells this write really changes. A cell write keeps the cell even
	// when it rewrites the current value: the client operation has to reach the
	// log.
	merged := make(map[string]any, len(record.Data)+len(normalized))
	for fieldID, value := range record.Data {
		merged[fieldID] = value
	}
	changed := make([]string, 0, len(normalized))
	previous := make(map[string]any, len(normalized))
	touched := make(map[string]any, len(normalized))
	for _, fieldID := range sortedKeys(normalized) {
		field, known := sess.set.byID[fieldID]
		if !known {
			continue
		}
		value := normalized[fieldID]
		old, had := merged[fieldID]
		equal := had && valuesEqual(sess.s.registry, field, old, value)
		if equal && single == nil {
			continue
		}
		if !had && value == nil {
			continue
		}
		changed = append(changed, fieldID)
		if had {
			previous[fieldID] = old
		} else {
			previous[fieldID] = nil
		}
		if value == nil {
			delete(merged, fieldID)
		} else {
			merged[fieldID] = value
		}
		if !equal {
			touched[fieldID] = value
		}
	}
	if !creating && len(changed) == 0 && single == nil {
		// Nothing actually changed: no version bump, no operation, no audit.
		out.Record = record
		out.OldVersion = record.Version
		out.Changed = map[string]any{}
		return out, nil
	}

	// 5. The database-backed values of the cells this write stores.
	if err := sess.validateFieldValues(ctx, touched); err != nil {
		return out, err
	}

	// 6. Relation derivation: a relation value is a cache of the edge table, so
	// the derived value replaces the submitted one before anything reads it.
	//
	// A dry run stops here: the derived value is what the edges say after the
	// edge writes, and a preview writes nothing (keeping it out of the edge
	// table is what makes it a dry run). The gap is not hidden: the caller
	// reports it in warnings[] and docs/records.md documents the difference.
	recordID := req.RecordID
	if creating && !preview {
		recordID = sess.s.newID()
	}
	if len(touched) > 0 && !preview {
		derived, err := sess.maintainRelations(ctx, recordID, touched)
		if err != nil {
			return out, err
		}
		for fieldID, value := range derived {
			if value == nil {
				delete(merged, fieldID)
				continue
			}
			merged[fieldID] = value
		}
	}

	// 7. The row predicate, on the values the write will store: the derived
	// relation values are in and, for a create, so are the server-maintained ones.
	autoNumber := int64(0)
	if creating {
		if !preview {
			number, err := sess.nextAutoNumber(ctx)
			if err != nil {
				return out, err
			}
			autoNumber = number
		}
		sess.injectSystemValues(merged, autoNumber)
	}
	if !sess.matchesRow(merged) {
		return out, policy.RowForbidden()
	}

	// 8. The unique values. A preview reads them, a write replaces them.
	after := changedValues(changed, merged)
	uniqueValues := normalized
	if creating || single != nil || replaying {
		uniqueValues = after
	}
	if preview {
		if err := sess.checkUnique(ctx, req.RecordID, uniqueValues); err != nil {
			return out, err
		}
	} else if err := sess.applyUnique(ctx, recordID, uniqueValues); err != nil {
		return out, err
	}

	// 9. The row write and the derived index.
	out.OldVersion = record.Version
	out.Changed = after
	out.Previous = previous
	out.Created = creating
	if single != nil {
		out.Overwritten = !single.StrictVersion && req.Expected != nil &&
			*req.Expected != record.Version &&
			!valuesEqual(sess.s.registry, sess.set.byID[single.FieldID], previous[single.FieldID], after[single.FieldID])
	}
	if preview {
		record.Data = merged
		if creating {
			record.ID = recordID
			record.TenantID = sess.table.TenantID
			record.TableID = sess.table.ID
			record.Version = 1
		}
		out.Record = record
		return out, nil
	}
	actor := sess.sub.UserID
	if creating {
		record = Record{
			ID: recordID, TenantID: sess.table.TenantID, TableID: sess.table.ID,
			Data: merged, Version: 1, CreatedAt: sess.now, UpdatedAt: sess.now,
			CreatedBy: &actor, UpdatedBy: &actor,
		}
		if err := insertRecord(ctx, sess.tx, record); err != nil {
			return out, err
		}
	} else {
		record.Version = out.OldVersion + 1
		record.Data = merged
		record.UpdatedAt = sess.now
		record.UpdatedBy = &actor
		sess.injectUpdateValues(record.Data)
		if err := updateRecordRow(ctx, sess.tx, record); err != nil {
			return out, err
		}
	}
	if err := sess.maintainSearchIndex(ctx, record); err != nil {
		return out, err
	}

	// 10. One operation per changed cell and the audit entry the call site names.
	for _, fieldID := range changed {
		op := Operation{
			RecordID: record.ID, FieldID: fieldID, BaseVersion: out.OldVersion, ResultVersion: record.Version,
			Kind: OpCellWrite, Before: previous[fieldID], After: after[fieldID],
		}
		if single != nil {
			op.ClientOpID = single.ClientOpID
			op.Overwritten = out.Overwritten && single.FieldID == fieldID
		}
		sess.addOp(op)
	}
	if creating {
		sess.records++
	}
	out.Record = record
	if req.Audit != nil {
		sess.addAudit(req.Audit.Action, auditValue(req.Audit.Before, out), auditValue(req.Audit.After, out), record.ID)
	}
	return out, nil
}

// auditValue applies one audit builder of a request to the write outcome.
func auditValue(build func(writeResult) any, res writeResult) any {
	if build == nil {
		return nil
	}
	return build(res)
}

// changedValues reads the stored value of every changed cell; a cleared cell is
// present with a nil value.
func changedValues(fieldIDs []string, data map[string]any) map[string]any {
	out := make(map[string]any, len(fieldIDs))
	for _, fieldID := range fieldIDs {
		value, present := data[fieldID]
		if !present {
			value = nil
		}
		out[fieldID] = value
	}
	return out
}

// checkWriteVersion is the version decision of a mode: a create has none, a
// replay is resolved by its target point, an update requires the submitted
// version and a cell write reports the overwrite unless it is strict.
func checkWriteVersion(req writeRequest, record Record) error {
	switch req.Mode {
	case ModeReplay:
		return nil
	case ModeLWW, ModePreview:
		if req.Cell != nil {
			if req.Cell.StrictVersion && req.Expected != nil && record.Version != *req.Expected {
				return errVersionConflict(*req.Expected, record.Version, recordSummary(record))
			}
			return nil
		}
		if req.Expected == nil {
			if req.Mode == ModePreview {
				// A dry run of an update may leave the version out; it answers the diff,
				// not the conflict.
				return nil
			}
			return errValidation("version is required", []map[string]any{
				fieldDiagnostic("version", "version is required"),
			})
		}
		if record.Version != *req.Expected {
			return errVersionConflict(*req.Expected, record.Version, recordSummary(record))
		}
		return nil
	}
	return nil
}

// writeTarget loads the record a write targets: a locked row for a real write,
// a plain read for a preview (which holds no transaction and takes no lock).
func (sess *writeSession) writeTarget(ctx context.Context, recordID string, preview bool) (Record, error) {
	var (
		target Record
		err    error
	)
	if preview {
		target, err = recordByID(ctx, sess.q, sess.table.TenantID, sess.table.ID, recordID, false)
	} else {
		target, err = recordForUpdate(ctx, sess.q, sess.table.TenantID, sess.table.ID, recordID, false)
	}
	return db.One("record", target, err)
}

// checkCellField rejects a cell write the field alone decides: an unknown field
// is a validation failure, a server-assigned one is read-only and one outside
// the caller's writable set is forbidden.
func (sess *writeSession) checkCellField(fieldID string) error {
	field, known := sess.set.byID[fieldID]
	if !known {
		return errValidation("field does not exist", []map[string]any{
			fieldDiagnostic(fieldID, "field does not exist"),
		})
	}
	if field.System || sess.s.registry.IsServerAssigned(field.Type) {
		return errReadOnlyField([]string{fieldID})
	}
	if _, ok := sess.writable[fieldID]; !ok {
		return policy.FieldForbidden([]string{fieldID})
	}
	return nil
}

// createOne creates one record. It is the ModeStrict entry of the write path.
func (sess *writeSession) createOne(ctx context.Context, writes map[string]any) (Record, error) {
	audit := (*writeAudit)(nil)
	if sess.summary == nil {
		// A bulk write audits itself once (import.submit/succeed/fail); the
		// per-record entry would add one row per imported record and the operations
		// log already carries the record-level history.
		audit = &writeAudit{
			Action: "record.create",
			After: func(res writeResult) any {
				return map[string]any{
					"table_id": sess.table.ID, "record_id": res.Record.ID, "fields": sortedKeys(res.Record.Data),
				}
			},
		}
	}
	result, err := sess.apply(ctx, writeRequest{Mode: ModeStrict, Values: writes, Audit: audit})
	if err != nil {
		return Record{}, err
	}
	return result.Record, nil
}

// updateOne applies the submitted cells to an existing record. It is the
// ModeLWW entry of the write path: the version is mandatory, a mismatch is a
// 409 that never overwrites, and only fields whose value really changes produce
// an operation.
func (sess *writeSession) updateOne(ctx context.Context, recordID string, writes map[string]any, expected *int64) (Record, error) {
	audit := &writeAudit{
		Action: "record.update",
		Before: func(res writeResult) any {
			return map[string]any{
				"table_id": sess.table.ID, "record_id": res.Record.ID,
				"fields": sortedKeys(res.Changed), "version": res.OldVersion,
			}
		},
		After: func(res writeResult) any {
			return map[string]any{
				"table_id": sess.table.ID, "record_id": res.Record.ID,
				"fields": sortedKeys(res.Changed), "version": res.Record.Version,
			}
		},
	}
	result, err := sess.apply(ctx, writeRequest{
		Mode: ModeLWW, RecordID: recordID, Values: writes, Expected: expected, Audit: audit,
	})
	if err != nil {
		return Record{}, err
	}
	return result.Record, nil
}

// deleteOne soft deletes one record. Deleting an already deleted record is
// idempotent and produces neither an operation nor an audit entry.
//
// A delete is a record lifecycle transition, not a cell write: it has no mode,
// no diff and no field validation, so it stays outside writeRecord.
func (sess *writeSession) deleteOne(ctx context.Context, recordID string, expected *int64) (Record, bool, error) {
	row, rowErr := recordForUpdate(ctx, sess.q, sess.table.TenantID, sess.table.ID, recordID, true)
	record, err := db.One("record", row, rowErr)
	if err != nil {
		return Record{}, false, err
	}
	if record.DeletedAt != nil {
		return record, false, nil
	}
	if expected != nil && record.Version != *expected {
		return Record{}, false, errVersionConflict(*expected, record.Version, recordSummary(record))
	}
	if !sess.matchesRow(record.Data) {
		return Record{}, false, policy.RowForbidden()
	}
	oldVersion := record.Version
	record.Version = oldVersion + 1
	record.UpdatedAt = sess.now
	actor := sess.sub.UserID
	record.UpdatedBy = &actor
	if err := softDeleteRecordRow(ctx, sess.tx, record, sess.now); err != nil {
		return Record{}, false, err
	}
	if err := sess.dropSearchIndex(ctx, record.ID); err != nil {
		return Record{}, false, err
	}
	record.DeletedAt = &sess.now
	if err := data.DeleteUniqueValuesForRecord(ctx, sess.tx, sess.table.ID, record.ID); err != nil {
		return Record{}, false, err
	}
	sess.addOp(Operation{
		RecordID: record.ID, BaseVersion: oldVersion, ResultVersion: record.Version,
		Kind: OpRecordDeleted,
	})
	sess.addAudit("record.delete",
		map[string]any{"table_id": sess.table.ID, "record_id": record.ID, "version": oldVersion},
		map[string]any{"table_id": sess.table.ID, "record_id": record.ID, "version": record.Version, "status": "deleted"},
		record.ID)
	sess.records--
	return record, true, nil
}

// restoreOne clears the deletion mark of a record deleted within the restore
// window. The version stays continuous across delete and restore.
//
// This is the undelete of a soft-deleted row, not a replay of history: the
// history replay is writeRecord(ModeReplay).
func (sess *writeSession) restoreOne(ctx context.Context, recordID string) (Record, bool, error) {
	row, rowErr := recordForUpdate(ctx, sess.q, sess.table.TenantID, sess.table.ID, recordID, true)
	record, err := db.One("record", row, rowErr)
	if err != nil {
		return Record{}, false, err
	}
	if record.DeletedAt == nil {
		return record, false, nil
	}
	if record.DeletedAt.Before(sess.s.restoreDeadline()) {
		return Record{}, false, errs.NotFound("record")
	}
	if !sess.matchesRow(record.Data) {
		return Record{}, false, policy.RowForbidden()
	}
	if err := sess.restoreUnique(ctx, record); err != nil {
		return Record{}, false, err
	}
	oldVersion := record.Version
	record.Version = oldVersion + 1
	record.UpdatedAt = sess.now
	actor := sess.sub.UserID
	record.UpdatedBy = &actor
	if err := restoreRecordRow(ctx, sess.tx, record, sess.now); err != nil {
		return Record{}, false, err
	}
	if err := sess.maintainSearchIndex(ctx, record); err != nil {
		return Record{}, false, err
	}
	record.DeletedAt = nil
	sess.addOp(Operation{
		RecordID: record.ID, BaseVersion: oldVersion, ResultVersion: record.Version,
		Kind: OpRecordRestored,
	})
	sess.addAudit("record.restore",
		map[string]any{"table_id": sess.table.ID, "record_id": record.ID, "version": oldVersion},
		map[string]any{"table_id": sess.table.ID, "record_id": record.ID, "version": record.Version, "status": "active"},
		record.ID)
	sess.records++
	return record, true, nil
}

// normalize validates and normalizes a submitted data object, turning the
// problem buckets into the fixed error codes of the write path.
func (sess *writeSession) normalize(ctx context.Context, writes map[string]any) (map[string]any, error) {
	out, err := sess.normalizer().normalize(ctx, sess.q, sess.sub.TenantID, writes)
	if err != nil {
		return nil, err
	}
	if len(out.ReadOnly) > 0 {
		return nil, errReadOnlyField(sortedCopy(out.ReadOnly))
	}
	if len(out.Forbidden) > 0 {
		return nil, policy.FieldForbidden(sortedCopy(out.Forbidden))
	}
	if len(out.Diagnostics) > 0 {
		return nil, errValidation("record is invalid", out.Diagnostics)
	}
	return out.Values, nil
}

// applyUnique replaces the unique rows of the submitted fields. A conflict is
// the 409 validation.duplicate_value of the specification; the database
// primary key arbitrates concurrent writers, so only one side succeeds.
func (sess *writeSession) applyUnique(ctx context.Context, recordID string, values map[string]any) error {
	for _, fieldID := range sortedKeys(values) {
		field, known := sess.set.byID[fieldID]
		if !known || !field.Unique {
			continue
		}
		if err := data.DeleteUniqueValue(ctx, sess.q, sess.table.ID, field.ID, recordID); err != nil {
			return err
		}
		canonical, ok := data.CanonicalUniqueValue(sess.s.registry, field, values[fieldID])
		if !ok {
			continue
		}
		inserted, err := data.InsertUniqueValue(ctx, sess.q, data.UniqueValue{
			TenantID: sess.table.TenantID, TableID: sess.table.ID, FieldID: field.ID,
			RecordID: recordID, Value: canonical,
		})
		if err != nil {
			return err
		}
		if inserted {
			continue
		}
		owner, err := uniqueRecordID(ctx, sess.q, sess.table.ID, field.ID, data.UniqueValueHash(canonical))
		if err != nil {
			return err
		}
		if owner == recordID {
			continue
		}
		return errDuplicateValue(field.ID, owner)
	}
	return nil
}

// checkUnique reports the unique conflict a real write would hit without
// reserving anything: a preview never writes the auxiliary rows.
func (sess *writeSession) checkUnique(ctx context.Context, recordID string, values map[string]any) error {
	for _, fieldID := range sortedKeys(values) {
		field, known := sess.set.byID[fieldID]
		if !known || !field.Unique {
			continue
		}
		canonical, ok := data.CanonicalUniqueValue(sess.s.registry, field, values[fieldID])
		if !ok {
			continue
		}
		owner, err := uniqueRecordID(ctx, sess.q, sess.table.ID, field.ID, data.UniqueValueHash(canonical))
		if err != nil {
			return err
		}
		if owner != "" && owner != recordID {
			return errDuplicateValue(field.ID, owner)
		}
	}
	return nil
}

// restoreUnique rebuilds the unique rows of a restored record.
func (sess *writeSession) restoreUnique(ctx context.Context, record Record) error {
	for _, fieldID := range sortedKeys(record.Data) {
		field, known := sess.set.byID[fieldID]
		if !known || !field.Unique {
			continue
		}
		canonical, ok := data.CanonicalUniqueValue(sess.s.registry, field, record.Data[fieldID])
		if !ok {
			continue
		}
		inserted, err := data.InsertUniqueValue(ctx, sess.tx, data.UniqueValue{
			TenantID: sess.table.TenantID, TableID: sess.table.ID, FieldID: field.ID,
			RecordID: record.ID, Value: canonical,
		})
		if err != nil {
			return err
		}
		if !inserted {
			owner, err := uniqueRecordID(ctx, sess.tx, sess.table.ID, field.ID, data.UniqueValueHash(canonical))
			if err != nil {
				return err
			}
			return errDuplicateValue(field.ID, owner)
		}
	}
	return nil
}

// nextAutoNumber returns the next auto number of the table. A batch reserves
// its whole block once so the counter row is updated a single time; a single
// create reserves one number.
func (sess *writeSession) nextAutoNumber(ctx context.Context) (int64, error) {
	if !sess.needsAutoNumber() {
		return 0, nil
	}
	if len(sess.autoPool) > 0 {
		next := sess.autoPool[0]
		sess.autoPool = sess.autoPool[1:]
		return next, nil
	}
	first, err := allocateAutoNumbers(ctx, sess.tx, sess.table.ID, 1)
	if err != nil {
		return 0, err
	}
	return first, nil
}

// preallocateAutoNumbers reserves the auto-number block of a batch.
func (sess *writeSession) preallocateAutoNumbers(ctx context.Context, n int) error {
	if n <= 0 || !sess.needsAutoNumber() {
		return nil
	}
	first, err := allocateAutoNumbers(ctx, sess.tx, sess.table.ID, int64(n))
	if err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		sess.autoPool = append(sess.autoPool, first+int64(i))
	}
	return nil
}

// needsAutoNumber reports whether the table carries an auto-number field.
func (sess *writeSession) needsAutoNumber() bool {
	for _, field := range sess.set.list {
		if field.Type == fieldtype.AutoNumber {
			return true
		}
	}
	return false
}

// injectSystemValues writes the server-maintained fields of a new record.
func (sess *writeSession) injectSystemValues(cellData map[string]any, autoNumber int64) {
	nowText := sess.now.Format(fieldtype.TimestampLayout)
	actor := sess.sub.UserID
	for _, field := range sess.set.list {
		switch field.Type {
		case fieldtype.CreatedTime, fieldtype.UpdatedTime:
			cellData[field.ID] = nowText
		case fieldtype.CreatedBy, fieldtype.UpdatedBy:
			cellData[field.ID] = actor
		case fieldtype.AutoNumber:
			if autoNumber > 0 {
				cellData[field.ID] = autoNumber
			}
		}
	}
}

// injectUpdateValues refreshes the updated time and by fields of a record.
func (sess *writeSession) injectUpdateValues(cellData map[string]any) {
	nowText := sess.now.Format(fieldtype.TimestampLayout)
	actor := sess.sub.UserID
	for _, field := range sess.set.list {
		switch field.Type {
		case fieldtype.UpdatedTime:
			cellData[field.ID] = nowText
		case fieldtype.UpdatedBy:
			cellData[field.ID] = actor
		}
	}
}

// valuesEqual compares a stored value with a normalized value through the type
// registry, so a multi-select decoded as []any matches its []string form.
func valuesEqual(registry *fieldtype.Registry, field data.Field, left, right any) bool {
	normalizedLeft, errLeft := registry.NormalizeValue(field.Type, field.ValueContext(), left)
	normalizedRight, errRight := registry.NormalizeValue(field.Type, field.ValueContext(), right)
	if errLeft != nil || errRight != nil {
		return reflect.DeepEqual(left, right)
	}
	return reflect.DeepEqual(normalizedLeft, normalizedRight)
}

// recordSummary is the current-value summary attached to a version conflict.
func recordSummary(record Record) map[string]any {
	return map[string]any{"data": record.Data, "version": record.Version, "updated_at": record.UpdatedAt}
}

// render trims the record payload to the fields the caller may read and lists
// the omitted ones.
func (sess *writeSession) render(record Record) Record {
	readable := make(map[string]struct{}, len(sess.desc.ReadableFields))
	for _, fieldID := range sess.desc.ReadableFields {
		readable[fieldID] = struct{}{}
	}
	out := record
	out.Data = make(map[string]any, len(record.Data))
	omitted := make([]string, 0, 4)
	for _, field := range sess.set.list {
		value, present := record.Data[field.ID]
		if _, ok := readable[field.ID]; !ok {
			if present {
				omitted = append(omitted, field.ID)
			}
			continue
		}
		if present {
			out.Data[field.ID] = value
		}
	}
	sort.Strings(omitted)
	out.FieldsOmitted = omitted
	// The capability is computed on the stored values, before the trim above,
	// so a row predicate that reads a field this caller may not read still
	// answers correctly.
	out.CanWrite, out.FieldsWritable = sess.capability().Of(record.Data)
	return out
}

// sortedKeys lists the keys of a value map in deterministic order.
func sortedKeys(values map[string]any) []string {
	out := make([]string, 0, len(values))
	for key := range values {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func sortedCopy(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}
