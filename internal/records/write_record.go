package records

import (
	"context"
	"reflect"
	"sort"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
)

// createOne validates one record, assigns its server values, checks the unique
// values and the row scope, inserts it and appends one operation per non-empty
// client-writable cell.
func (sess *writeSession) createOne(ctx context.Context, writes map[string]any) (Record, error) {
	if writes == nil {
		return Record{}, errValidation("data is required", []map[string]any{
			fieldDiagnostic("data", "data is required"),
		})
	}
	if err := sess.s.checkRecordLimit(sess.table.TenantID, sess.table, sess.records+1); err != nil {
		return Record{}, err
	}
	normalized, err := sess.normalize(ctx, writes)
	if err != nil {
		return Record{}, err
	}
	if diags := checkRequired(sess.set, normalized, true); len(diags) > 0 {
		return Record{}, errValidation("record is invalid", diags)
	}
	if err := sess.validateFieldValues(ctx, normalized); err != nil {
		return Record{}, err
	}
	recordID := sess.s.newID()
	// Relation fields are derived from the edge table: the maintenance writes the
	// edges of this record first and the stored value follows from them.
	derived, err := sess.maintainRelations(ctx, recordID, normalized)
	if err != nil {
		return Record{}, err
	}
	applyDerived(normalized, derived)
	cellData := make(map[string]any, len(normalized)+4)
	for fieldID, value := range normalized {
		cellData[fieldID] = value
	}
	autoNumber, err := sess.nextAutoNumber(ctx)
	if err != nil {
		return Record{}, err
	}
	sess.injectSystemValues(cellData, autoNumber)

	if err := sess.applyUnique(ctx, recordID, normalized); err != nil {
		return Record{}, err
	}
	if !sess.matchesRow(cellData) {
		return Record{}, errRowForbidden()
	}
	now := sess.now
	actor := sess.sub.UserID
	record := Record{
		ID: recordID, TenantID: sess.table.TenantID, TableID: sess.table.ID,
		Data: cellData, Version: 1, CreatedAt: now, UpdatedAt: now,
		CreatedBy: &actor, UpdatedBy: &actor,
	}
	if err := insertRecord(ctx, sess.tx, record); err != nil {
		return Record{}, err
	}
	if err := sess.maintainSearchIndex(ctx, record); err != nil {
		return Record{}, err
	}
	for _, field := range sess.set.list {
		if field.System || sess.s.registry.IsServerAssigned(field.Type) {
			continue
		}
		value, present := cellData[field.ID]
		if !present || isEmptyValue(value) {
			continue
		}
		sess.addOp(Operation{
			RecordID: record.ID, FieldID: field.ID, BaseVersion: 0, ResultVersion: 1,
			Kind: OpCellWrite, After: value,
		})
	}
	if sess.summary == nil {
		// A bulk write audits itself once (import.submit/succeed/fail); the
		// per-record entry would add one row per imported record and the
		// operations log already carries the record-level history.
		sess.addAudit("record.create",
			nil,
			map[string]any{"table_id": sess.table.ID, "record_id": record.ID, "fields": sortedKeys(cellData)},
			record.ID)
	}
	sess.records++
	return record, nil
}

// updateOne applies the submitted cells to an existing record. The version is
// mandatory and a mismatch is a 409 that never overwrites. Only fields whose
// value actually changes produce an operation, and the version is bumped once.
func (sess *writeSession) updateOne(ctx context.Context, recordID string, writes map[string]any, expected *int64) (Record, error) {
	if writes == nil {
		return Record{}, errValidation("data is required", []map[string]any{
			fieldDiagnostic("data", "data is required"),
		})
	}
	if expected == nil {
		return Record{}, errValidation("version is required", []map[string]any{
			fieldDiagnostic("version", "version is required"),
		})
	}
	row, rowErr := recordForUpdate(ctx, sess.tx, sess.table.TenantID, sess.table.ID, recordID, false)
	record, err := db.One("record", row, rowErr)
	if err != nil {
		return Record{}, err
	}
	if record.Version != *expected {
		return Record{}, errVersionConflict(*expected, record.Version, recordSummary(record))
	}
	normalized, err := sess.normalize(ctx, writes)
	if err != nil {
		return Record{}, err
	}
	if diags := checkRequired(sess.set, normalized, false); len(diags) > 0 {
		return Record{}, errValidation("record is invalid", diags)
	}
	merged := make(map[string]any, len(record.Data)+len(normalized))
	for fieldID, value := range record.Data {
		merged[fieldID] = value
	}
	changed := make([]string, 0, len(normalized))
	before := make(map[string]any, len(normalized))
	for fieldID, value := range normalized {
		field := sess.set.byID[fieldID]
		old, had := merged[fieldID]
		if had && valuesEqual(sess.s.registry, field, old, value) {
			continue
		}
		if !had && value == nil {
			continue
		}
		changed = append(changed, fieldID)
		if had {
			before[fieldID] = old
		} else {
			before[fieldID] = nil
		}
		if value == nil {
			delete(merged, fieldID)
		} else {
			merged[fieldID] = value
		}
	}
	if len(changed) == 0 {
		// Nothing actually changed: no version bump, no operation, no audit.
		return record, nil
	}
	sort.Strings(changed)
	// Only the values this update actually writes are re-validated, so echoing
	// an unchanged (possibly dangling) link value back does not fail the write.
	submitted := make(map[string]any, len(changed))
	for _, fieldID := range changed {
		submitted[fieldID] = merged[fieldID]
	}
	if err := sess.validateFieldValues(ctx, submitted); err != nil {
		return Record{}, err
	}
	// The submitted relation values are the desired edge set: the maintenance
	// writes and deletes the edges, derives the stored value from them and keeps
	// the reverse side of a bidirectional relation in step.
	derived, err := sess.maintainRelations(ctx, record.ID, submitted)
	if err != nil {
		return Record{}, err
	}
	for fieldID := range derived {
		applyDerived(merged, map[string]any{fieldID: derived[fieldID]})
		normalized[fieldID] = derived[fieldID]
	}
	if !sess.matchesRow(merged) {
		return Record{}, errRowForbidden()
	}
	if err := sess.applyUnique(ctx, record.ID, normalized); err != nil {
		return Record{}, err
	}
	oldVersion := record.Version
	record.Version = oldVersion + 1
	record.Data = merged
	record.UpdatedAt = sess.now
	actor := sess.sub.UserID
	record.UpdatedBy = &actor
	sess.injectUpdateValues(record.Data)
	if err := updateRecordRow(ctx, sess.tx, record); err != nil {
		return Record{}, err
	}
	if err := sess.maintainSearchIndex(ctx, record); err != nil {
		return Record{}, err
	}
	for _, fieldID := range changed {
		sess.addOp(Operation{
			RecordID: record.ID, FieldID: fieldID, BaseVersion: oldVersion, ResultVersion: record.Version,
			Kind: OpCellWrite, Before: before[fieldID], After: normalized[fieldID],
		})
	}
	sess.addAudit("record.update",
		map[string]any{"table_id": sess.table.ID, "record_id": record.ID, "fields": changed, "version": oldVersion},
		map[string]any{"table_id": sess.table.ID, "record_id": record.ID, "fields": changed, "version": record.Version},
		record.ID)
	return record, nil
}

// deleteOne soft deletes one record. Deleting an already deleted record is
// idempotent and produces neither an operation nor an audit entry.
func (sess *writeSession) deleteOne(ctx context.Context, recordID string, expected *int64) (Record, bool, error) {
	row, rowErr := recordForUpdate(ctx, sess.tx, sess.table.TenantID, sess.table.ID, recordID, true)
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
		return Record{}, false, errRowForbidden()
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
func (sess *writeSession) restoreOne(ctx context.Context, recordID string) (Record, bool, error) {
	row, rowErr := recordForUpdate(ctx, sess.tx, sess.table.TenantID, sess.table.ID, recordID, true)
	record, err := db.One("record", row, rowErr)
	if err != nil {
		return Record{}, false, err
	}
	if record.DeletedAt == nil {
		return record, false, nil
	}
	if record.DeletedAt.Before(sess.s.restoreDeadline()) {
		return Record{}, false, errNotFound("record")
	}
	if !sess.matchesRow(record.Data) {
		return Record{}, false, errRowForbidden()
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
	out, err := sess.normalizer().normalize(ctx, sess.tx, sess.sub.TenantID, writes)
	if err != nil {
		return nil, err
	}
	if len(out.ReadOnly) > 0 {
		return nil, errReadOnlyField(sortedCopy(out.ReadOnly))
	}
	if len(out.Forbidden) > 0 {
		return nil, errFieldForbidden(sortedCopy(out.Forbidden))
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
	fieldIDs := make([]string, 0, len(values))
	for fieldID := range values {
		fieldIDs = append(fieldIDs, fieldID)
	}
	sort.Strings(fieldIDs)
	for _, fieldID := range fieldIDs {
		field := sess.set.byID[fieldID]
		if !field.Unique {
			continue
		}
		if err := data.DeleteUniqueValue(ctx, sess.tx, sess.table.ID, field.ID, recordID); err != nil {
			return err
		}
		canonical, ok := data.CanonicalUniqueValue(sess.s.registry, field, values[fieldID])
		if !ok {
			continue
		}
		inserted, err := data.InsertUniqueValue(ctx, sess.tx, data.UniqueValue{
			TenantID: sess.table.TenantID, TableID: sess.table.ID, FieldID: field.ID,
			RecordID: recordID, Value: canonical,
		})
		if err != nil {
			return err
		}
		if inserted {
			continue
		}
		owner, err := uniqueRecordID(ctx, sess.tx, sess.table.ID, field.ID, data.UniqueValueHash(canonical))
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

// restoreUnique rebuilds the unique rows of a restored record.
func (sess *writeSession) restoreUnique(ctx context.Context, record Record) error {
	fieldIDs := make([]string, 0, len(record.Data))
	for fieldID := range record.Data {
		fieldIDs = append(fieldIDs, fieldID)
	}
	sort.Strings(fieldIDs)
	for _, fieldID := range fieldIDs {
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
