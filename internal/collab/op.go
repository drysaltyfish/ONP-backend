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
// non-mergeable types, the document of a text cell for character-level
// updates); validation, uniqueness, row scope, the version, the sequence, the
// operation row and the audit entry are all records.ApplyCell's, which is why
// the channel has no SQL write path.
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

	// The field definition and the current value are the two inputs of every
	// arbitration rule. The read scope authorizes record:read, which a write-only
	// caller does not hold; the field type is still resolved from the table
	// schema below, because a text cell that cannot be read cannot be merged.
	scope, scopeErr := s.svc.record.ReadScope(s.ctx, s.tableID)
	var (
		record     records.Record
		recordErr  error
		field      data.Field
		fieldKnown bool
	)
	if scopeErr == nil {
		field, fieldKnown = fieldOf(scope.Fields, in.FieldID)
		record, recordErr = s.svc.record.GetRecordInScope(s.ctx, scope, in.RecordID)
	} else {
		recordErr = scopeErr
	}
	isText, err := s.svc.textCell(s.ctx, s.tableID, in.FieldID, field, fieldKnown)
	if err != nil {
		s.sendOpError(opID, err)
		return
	}
	if isText && recordErr != nil {
		// A text cell whose current value cannot be read cannot be merged:
		// writing the client's value would silently replace a paragraph with it.
		// The binary member already refuses that way; the value member follows.
		s.sendOpError(opID, recordErr)
		return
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
		if isText {
			// A character-level update: the document of the cell arbitrates, not
			// the paragraph merge. The module re-reads the record under the
			// lock of that document, so the value it judges against is the value
			// it writes back from.
			s.handleTextOp(in, baseVersion)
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
	var report *MergeReport
	if isText {
		value, report = s.svc.mergeText(s.ctx, record, field, baseVersion, in.Value)
	}
	hints := records.BroadcastHints{}
	if isText {
		hints = records.BroadcastHints{TextRecordID: record.ID, TextFieldID: field.ID}
		if report != nil {
			hints.MergeReport = report
		}
	}
	cell, err := s.svc.record.ApplyCell(s.ctx, records.ApplyCellRequest{
		TableID: s.tableID, RecordID: in.RecordID, FieldID: in.FieldID,
		BaseVersion: baseVersion, Value: value, ActorID: s.userID,
		ClientOpID: opID, Mode: records.CellLWW, Broadcast: hints,
	})
	if err != nil {
		s.sendOpError(opID, err)
		return
	}
	if isText {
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
	s.confirmUnpublished(opID, cell.Seq)
}

// confirmUnpublished answers an operation the broadcast did not deliver to this
// connection: the write is committed but the initiator would otherwise wait for
// a frame that is not coming.
//
// The broadcast runs after the commit and is not ordered by the table row lock,
// so a later sequence can reach the sequencer first: the earlier frame then
// waits in the ordered buffer instead of being delivered. "Not delivered" is
// therefore not "not coming", and the sequencer decides: it owns the sequence
// as soon as it delivered or buffered it, and a direct answer here would carry
// the same sequence twice on this connection and ahead of its predecessor.
// Only a sequence no frame will ever bring — the broadcast failed — is answered
// from the operation log, through the same sequencer so a missing predecessor
// still orders it.
func (s *session) confirmUnpublished(opID string, seq int64) {
	if seq <= 0 || s.svc.sequencerOwns(s.tableID, seq) {
		return
	}
	stored, found, err := s.svc.store.lookupClientOp(s.ctx, s.tableID, s.userID, opID)
	if err == nil && found {
		if data, encErr := encode(duplicateFrameOf(stored)); encErr == nil {
			if s.enqueueSequenced(seq, data) {
				return
			}
		}
	}
	if opID != "" {
		s.sendError("internal.error", "the operation was committed but not confirmed", opID, nil)
	}
}

// enqueueSequenced hands one frame of an already committed sequence to the
// table sequencer, which is the single point that decides delivery order and
// deduplication. A table without a sequencer for this connection falls back to
// the queue: there is no order to preserve then.
func (s *session) enqueueSequenced(seq int64, data []byte) bool {
	if err := s.svc.submit(s.tableID, seq, data); err == nil && s.svc.sequencerOwns(s.tableID, seq) {
		return true
	}
	return s.pushFrame(data) != queueOverflow
}

// textCell reports whether one field of a table is a text field. The read scope
// answers it when it resolved; otherwise the definition comes from the table
// schema, because the read scope authorizes record:read, which a write-only
// caller does not hold. An unknown field is not a text field here: the write
// path answers that with its own field error.
func (s *Service) textCell(ctx context.Context, tableID, fieldID string, field data.Field, fieldKnown bool) (bool, error) {
	if fieldKnown {
		return field.Type == fieldtype.Text, nil
	}
	table, err := s.data.GetTable(ctx, tableID)
	if err != nil {
		return false, err
	}
	fields, err := s.data.FieldsForTable(ctx, s.pool, table.ID)
	if err != nil {
		return false, err
	}
	found, ok := fieldOf(fields, fieldID)
	if !ok {
		return false, nil
	}
	return found.Type == fieldtype.Text, nil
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

// mergeText arbitrates one whole-value text cell write. It returns the value to
// write and the report to hand back to the initiator.
//
// The report is nil when there is nothing to merge (a clear, a missing field or
// a non-text field): the write then goes to ApplyCell unchanged and the
// arbitration is plain last-write-wins.
func (s *Service) mergeText(ctx context.Context, record records.Record, field data.Field, baseVersion int64, clientValue any) (any, *MergeReport) {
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
		conflicts = []MergeConflict{}
	}
	return merged, &MergeReport{Conflicts: conflicts, ConflictCount: len(conflicts)}
}

// degradedMerge reports why a text write fell back to last-write-wins.
func degradedMerge(reason string) *MergeReport {
	return &MergeReport{Conflicts: []MergeConflict{}, Degraded: true, DegradedReason: reason}
}
