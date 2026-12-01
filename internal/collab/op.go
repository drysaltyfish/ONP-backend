package collab

import (
	"context"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/records"
)

// handleOp processes one cell-write intent in the order spec.md §8 fixes:
// message size and rate (readLoop) → field belongs to the table → table update
// and field write permission → row-level writability → locate the record →
// arbitrate → records.ApplyCell (one transaction) → broadcast by sequence.
//
// The arbitration here is only the collaboration policy (last-write-wins for
// non-mergeable types, paragraph merge for text); validation, uniqueness, row
// scope, the version, the sequence, the operation row and the audit entry are
// all records.ApplyCell's, which is why the channel has no SQL write path.
func (s *session) handleOp(in opFrame) {
	opID := in.ID
	if in.RecordID == "" || in.FieldID == "" {
		s.sendError(CodeValidation, "op needs record_id and field_id", opID, nil)
		return
	}
	baseVersion := int64(0)
	if in.BaseVersion != nil {
		baseVersion = *in.BaseVersion
	}
	if baseVersion < 0 {
		s.sendError(CodeValidation, "base_version must not be negative", opID, nil)
		return
	}

	// Idempotency: a repeated op id returns the first result and allocates
	// neither a version nor a sequence number.
	if opID != "" {
		stored, found, err := s.svc.store.lookupClientOp(s.ctx, s.tableID, s.userID, opID)
		if err != nil {
			s.sendError("internal.error", "internal server error", opID, nil)
			return
		}
		if found {
			s.enqueue(duplicateFrameOf(stored))
			return
		}
	}

	// The read scope is advisory here: it provides the field definition and the
	// current value for the merge. A caller allowed to write a cell but not to
	// read it must still be able to write (ApplyCell decides), and the merge
	// then degrades to last-write-wins instead of failing the operation.
	var (
		record     records.Record
		recordErr  error
		field      data.Field
		fieldKnown bool
	)
	if scope, err := s.svc.record.ReadScope(s.ctx, s.tableID); err == nil {
		record, recordErr = s.svc.record.GetRecordInScope(s.ctx, scope, in.RecordID)
		field, fieldKnown = fieldOf(scope.Fields, in.FieldID)
	} else {
		recordErr = err
	}

	if recordErr == nil && baseVersion > record.Version {
		// The client claims to have read a version the server has never
		// produced: no arbitration rule can apply.
		s.enqueue(conflictFrame{
			Type: FrameConflict, ID: opID, RecordID: in.RecordID, FieldID: in.FieldID,
			Reason: "base_version_ahead", CurrentVersion: record.Version,
			CurrentValue: record.Data[in.FieldID],
		})
		return
	}
	if len(in.TextUpdate) > 0 {
		if recordErr != nil {
			// A document cannot be merged into a record this caller cannot
			// read: the update carries positions that only the current value
			// can resolve. The write path's answer (record deleted, row
			// predicate, permission) is the right one.
			s.sendOpError(opID, recordErr)
			return
		}
		if fieldKnown && field.Type == fieldtype.Text {
			// A character-level update: the document of this cell arbitrates,
			// not the paragraph merge. The write, the version, the sequence and
			// the audit entry are still records.ApplyCell's.
			s.handleTextOp(in, record, field, baseVersion)
			return
		}
		if in.Value == nil {
			s.sendError(CodeValidation, "text_update requires a text field", opID,
				map[string]any{"field_id": in.FieldID})
			return
		}
		// A non-text field ignores the binary member and keeps last-write-wins.
	}
	value := in.Value
	var report *mergeReport
	if recordErr == nil && fieldKnown && field.Type == fieldtype.Text {
		value, report = s.svc.mergeText(s.ctx, record, field, baseVersion, in.Value)
	}

	ctx := s.ctx
	if report != nil {
		ctx = withMergeReport(ctx, report)
	}
	ctx, trace := withOpTrace(ctx)
	if _, err := s.svc.record.ApplyCell(ctx, records.ApplyCellRequest{
		TableID: s.tableID, RecordID: in.RecordID, FieldID: in.FieldID,
		BaseVersion: baseVersion, Value: value, ActorID: s.userID,
		ClientOpID: opID, Mode: records.CellLWW,
	}); err != nil {
		s.sendOpError(opID, err)
		return
	}
	if recordErr == nil && fieldKnown && field.Type == fieldtype.Text {
		// A paragraph-merged text write did not come from the document of the
		// cell, so that document can no longer claim to be the baseline of the
		// stored text: forget it. The next text op reseeds from the value.
		key := textKey{TableID: s.tableID, RecordID: record.ID, FieldID: field.ID}
		unlock := s.svc.lockText(key)
		dropErr := s.svc.store.dropText(s.ctx, key)
		unlock()
		if dropErr != nil {
			s.svc.log.WarnContext(s.ctx, "text document reset failed",
				"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID, "error", dropErr)
		}
	}
	// ApplyCell's post-commit publisher normally wakes this connection (the
	// initiator is a subscriber too). When it did not — a concurrent duplicate
	// was deduplicated by the write path, or the broadcast failed — answer
	// directly so the client always gets its confirmation.
	if !trace.published {
		stored, found, err := s.svc.store.lookupClientOp(s.ctx, s.tableID, s.userID, opID)
		if err == nil && found {
			s.enqueue(duplicateFrameOf(stored))
			return
		}
		if opID != "" {
			s.sendError("internal.error", "the operation was committed but not confirmed", opID, nil)
			return
		}
	}
}

// fieldOf finds one field definition in a read scope.
func fieldOf(fields []data.Field, fieldID string) (data.Field, bool) {
	for _, field := range fields {
		if field.ID == fieldID {
			return field, true
		}
	}
	return data.Field{}, false
}

// omittedField reports whether the read scope withheld the field value.
func omittedField(record records.Record, fieldID string) bool {
	for _, id := range record.FieldsOmitted {
		if id == fieldID {
			return true
		}
	}
	return false
}

// sendOpError renders one failed operation as a single frame and keeps the
// connection open. A record that no longer exists is a conflict (nothing to
// arbitrate), everything else reuses the REST code of the write path.
func (s *session) sendOpError(opID string, err error) {
	typed, ok := errs.As(err)
	if !ok {
		s.sendError("internal.error", "internal server error", opID, nil)
		return
	}
	if typed.Code == CodeNotFound {
		s.enqueue(conflictFrame{
			Type: FrameConflict, ID: opID, Reason: "record_deleted",
			CurrentVersion: 0, CurrentValue: nil,
		})
		return
	}
	s.sendError(typed.Code, typed.Message, opID, typed.Details)
}

// mergeText arbitrates one text cell write. It returns the value to write and
// the report to hand back to the initiator.
//
// The report is nil when there is nothing to merge (a clear, a missing field or
// a non-text field): the write then goes to ApplyCell unchanged and the
// arbitration is plain last-write-wins.
func (s *Service) mergeText(ctx context.Context, record records.Record, field data.Field, baseVersion int64, clientValue any) (any, *mergeReport) {
	if clientValue == nil {
		// Clearing a cell is explicit: it wins, no merge.
		return nil, nil
	}
	clientText, ok := clientValue.(string)
	if !ok {
		return clientValue, degradedMerge("client_not_text")
	}
	if omittedField(record, field.ID) {
		return clientValue, degradedMerge("field_not_readable")
	}
	currentText := ""
	if current, present := record.Data[field.ID]; present && current != nil {
		currentText, ok = current.(string)
		if !ok {
			return clientValue, degradedMerge("server_not_text")
		}
	}
	base, err := s.record.FieldValueAtVersion(ctx, record.TableID, record.ID, field.ID, baseVersion)
	if err != nil {
		s.log.WarnContext(ctx, "collab merge baseline unavailable",
			"table_id", record.TableID, "record_id", record.ID, "field_id", field.ID, "error", err)
		return clientValue, degradedMerge("baseline_unavailable")
	}
	if !base.Found {
		return clientValue, degradedMerge("baseline_unavailable")
	}
	baseText := ""
	if base.Value != nil {
		baseText, ok = base.Value.(string)
		if !ok {
			return clientValue, degradedMerge("baseline_not_text")
		}
	}
	merged, conflicts := merge3(baseText, currentText, clientText)
	if conflicts == nil {
		// The wire contract says conflicts is always an array.
		conflicts = []mergeConflict{}
	}
	return merged, &mergeReport{Conflicts: conflicts, ConflictCount: len(conflicts)}
}

// degradedMerge reports why a text write fell back to last-write-wins.
func degradedMerge(reason string) *mergeReport {
	return &mergeReport{Conflicts: []mergeConflict{}, Degraded: true, DegradedReason: reason}
}
