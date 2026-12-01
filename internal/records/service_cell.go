package records

import (
	"context"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
)

// ApplyCell is the single cell-write entry ticket 10 reuses. Strict mode
// rejects a stale base version (the REST update path); lww mode writes while
// the record exists and reports the value it overwrote. Both modes share the
// same validation, unique, row-scope, sequence, operation and audit path.
func (s *Service) ApplyCell(ctx context.Context, req ApplyCellRequest) (ApplyCellResult, error) {
	mode := req.Mode
	if mode == "" {
		mode = CellStrict
	}
	if mode != CellStrict && mode != CellLWW {
		return ApplyCellResult{}, errValidation("mode must be strict or lww", []map[string]any{
			fieldDiagnostic("mode", "mode must be strict or lww"),
		})
	}
	if req.ActorID != "" && req.ActorID != reqctx.UserID(ctx) {
		// The collaboration channel authenticates the connection itself and
		// passes the acting user explicitly; the write path still resolves that
		// user's grants from the request context.
		ctx = reqctx.WithUserID(ctx, req.ActorID)
	}
	sub, err := s.subject(ctx)
	if err != nil {
		return ApplyCellResult{}, err
	}
	if req.ClientOpID != "" {
		previous, found, err := operationByClientOp(ctx, s.pool, req.TableID, sub.UserID, req.ClientOpID)
		if err != nil {
			return ApplyCellResult{}, err
		}
		if found {
			return cellResultOf(previous), nil
		}
	}
	var (
		out      ApplyCellResult
		captured *writeSession
	)
	err = s.runWrite(ctx, req.TableID, policy.PermRecordUpdate, func(sess *writeSession) error {
		captured = sess
		result, err := sess.applyCell(ctx, req, mode)
		if err != nil {
			return err
		}
		out = result
		sess.respond(http.StatusOK, out)
		return nil
	})
	if err != nil {
		return ApplyCellResult{}, err
	}
	if len(captured.ops) > 0 {
		out.Seq = captured.ops[0].Seq
	}
	return out, nil
}

// applyCell performs the cell write inside an open session.
func (sess *writeSession) applyCell(ctx context.Context, req ApplyCellRequest, mode CellMode) (ApplyCellResult, error) {
	field, known := sess.set.byID[req.FieldID]
	if !known {
		return ApplyCellResult{}, errValidation("field does not exist", []map[string]any{
			fieldDiagnostic(req.FieldID, "field does not exist"),
		})
	}
	if field.System || sess.s.registry.IsServerAssigned(field.Type) {
		return ApplyCellResult{}, errReadOnlyField([]string{req.FieldID})
	}
	if _, ok := sess.writable[req.FieldID]; !ok {
		return ApplyCellResult{}, errFieldForbidden([]string{req.FieldID})
	}
	row, rowErr := recordForUpdate(ctx, sess.tx, sess.table.TenantID, sess.table.ID, req.RecordID, false)
	record, err := db.One("record", row, rowErr)
	if err != nil {
		return ApplyCellResult{}, err
	}
	if mode == CellStrict && record.Version != req.BaseVersion {
		return ApplyCellResult{}, errVersionConflict(req.BaseVersion, record.Version, recordSummary(record))
	}
	normalized, err := sess.normalizer().normalize(ctx, sess.tx, sess.sub.TenantID,
		map[string]any{req.FieldID: req.Value})
	if err != nil {
		return ApplyCellResult{}, err
	}
	if len(normalized.ReadOnly) > 0 {
		return ApplyCellResult{}, errReadOnlyField(normalized.ReadOnly)
	}
	if len(normalized.Forbidden) > 0 {
		return ApplyCellResult{}, errFieldForbidden(normalized.Forbidden)
	}
	if len(normalized.Diagnostics) > 0 {
		return ApplyCellResult{}, errValidation("record is invalid", normalized.Diagnostics)
	}
	value := normalized.Values[req.FieldID]
	if field.Required && isEmptyValue(value) {
		return ApplyCellResult{}, errValidation("record is invalid", []map[string]any{
			fieldDiagnostic(req.FieldID, "field is required"),
		})
	}
	merged := make(map[string]any, len(record.Data)+1)
	for key, existing := range record.Data {
		merged[key] = existing
	}
	previous, had := merged[req.FieldID]
	if !had {
		previous = nil
	}
	// Rewriting the current value writes nothing new, so it is validated like an
	// unchanged update is: not at all. A changed value is checked in the
	// transaction and rejects the cell write on failure.
	if !valuesEqual(sess.s.registry, field, previous, value) {
		if err := sess.validateFieldValues(ctx, map[string]any{req.FieldID: value}); err != nil {
			return ApplyCellResult{}, err
		}
		// A changed relation cell goes through the same edge maintenance as a
		// record write: the collaboration channel is not a second write path.
		derived, err := sess.maintainRelations(ctx, record.ID, map[string]any{req.FieldID: value})
		if err != nil {
			return ApplyCellResult{}, err
		}
		if next, ok := derived[req.FieldID]; ok {
			value = next
		}
	}
	if value == nil {
		delete(merged, req.FieldID)
	} else {
		merged[req.FieldID] = value
	}
	if !sess.matchesRow(merged) {
		return ApplyCellResult{}, errRowForbidden()
	}
	if err := sess.applyUnique(ctx, record.ID, map[string]any{req.FieldID: value}); err != nil {
		return ApplyCellResult{}, err
	}
	oldVersion := record.Version
	record.Version = oldVersion + 1
	record.Data = merged
	record.UpdatedAt = sess.now
	actor := sess.sub.UserID
	record.UpdatedBy = &actor
	sess.injectUpdateValues(record.Data)
	if err := updateRecordRow(ctx, sess.tx, record); err != nil {
		return ApplyCellResult{}, err
	}
	// The collaboration channel is not a second write path: the rendered text a
	// CRDT merge writes into records.data reaches the search index here, and the
	// index never reads text_crdt (spec D5.5).
	if err := sess.maintainSearchIndex(ctx, record); err != nil {
		return ApplyCellResult{}, err
	}
	overwritten := mode == CellLWW && req.BaseVersion != oldVersion &&
		!valuesEqual(sess.s.registry, field, previous, value)
	sess.addOp(Operation{
		RecordID: record.ID, FieldID: req.FieldID, BaseVersion: oldVersion, ResultVersion: record.Version,
		Kind: OpCellWrite, Before: previous, After: value,
		ClientOpID: req.ClientOpID, Overwritten: overwritten,
	})
	beforeSummary := map[string]any{
		"table_id": sess.table.ID, "record_id": record.ID, "fields": []string{req.FieldID}, "version": oldVersion,
	}
	afterSummary := map[string]any{
		"table_id": sess.table.ID, "record_id": record.ID, "fields": []string{req.FieldID}, "version": record.Version,
	}
	if mode == CellLWW {
		// The collaboration channel overwrites without a conflict, so the value
		// it replaced must stay auditable (spec.md §8, ticket 10).
		beforeSummary["previous_value"] = previous
		afterSummary["value"] = value
	}
	sess.addAudit("record.update", beforeSummary, afterSummary, record.ID)
	return ApplyCellResult{
		TableID: sess.table.ID, RecordID: record.ID, FieldID: req.FieldID,
		Value: value, PreviousValue: previous, Overwritten: overwritten,
		BaseVersion: req.BaseVersion, Version: record.Version,
	}, nil
}

// FieldValueAtVersion restores the value of one field at one record version
// from the operations log. It is the read-only entry ticket 10 uses to obtain
// the merge baseline; Found is false when the history needed to answer the
// question is not retained, so the caller degrades to last-write-wins instead
// of treating a missing baseline as an empty value.
func (s *Service) FieldValueAtVersion(ctx context.Context, tableID, recordID, fieldID string, version int64) (FieldValue, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return FieldValue{}, err
	}
	row, rowErr := recordByID(ctx, s.pool, sub.TenantID, tableID, recordID, true)
	record, err := db.One("record", row, rowErr)
	if err != nil {
		return FieldValue{}, err
	}
	result := FieldValue{RecordID: recordID, FieldID: fieldID, Version: version}
	if version < 1 || version > record.Version {
		return result, nil
	}
	if version == record.Version {
		result.Value = record.Data[fieldID]
		result.Found = true
		return result, nil
	}
	op, found, err := latestFieldOperation(ctx, s.pool, tableID, recordID, fieldID, version)
	if err != nil {
		return FieldValue{}, err
	}
	if found {
		result.Value = op.After
		result.Found = true
		return result, nil
	}
	if isEmptyValue(record.Data[fieldID]) {
		// The field never held a value, so "empty" is the correct answer.
		result.Found = true
		return result, nil
	}
	return result, nil
}

// cellResultOf rebuilds the result of an already applied collaboration
// operation, so a duplicated delivery allocates neither a version nor a
// sequence number.
func cellResultOf(op Operation) ApplyCellResult {
	return ApplyCellResult{
		TableID: op.TableID, RecordID: op.RecordID, FieldID: op.FieldID,
		Value: op.After, PreviousValue: op.Before,
		Overwritten: op.BaseVersion != op.ResultVersion-1,
		BaseVersion: op.BaseVersion, Version: op.ResultVersion, Seq: op.Seq,
	}
}
