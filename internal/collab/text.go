package collab

import (
	"context"
	"hash/fnv"

	"github.com/bitnp/onp-backend/internal/crdt"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/records"
)

// Degrade reasons of a text document (spec D5.4). They are written into the
// response warnings and into the alert, and never block the write: losing the
// character identity of a cell must not lose the cell.
const (
	// TextSnapshotMissing reports a cell that has text but no CRDT baseline: the
	// document was seeded from the stored value, which is enough to keep the
	// write, but a client that still holds the old character history has to
	// resync with text_state.
	TextSnapshotMissing = "snapshot_missing"
	// TextStateCorrupt reports a stored baseline or delta the decoder rejected.
	TextStateCorrupt = "state_corrupt"
	// TextStateDiverged reports a stored document that renders differently from
	// records.data, which happens when a write went around the document (a REST
	// update, a restore, a paragraph-merged collaboration write).
	TextStateDiverged = "state_diverged"
	// TextBaselineUnavailable reports an update whose items depend on content the
	// server does not hold; the items stay parked until the missing baseline
	// arrives, so the peer must resync.
	TextBaselineUnavailable = "baseline_unavailable"
)

// maxTextIncrementalBytes bounds the incremental answer of a text_state request.
// A peer that missed more than this receives the whole document instead, which
// keeps one catch-up inside the outbound queue limit of a connection.
const maxTextIncrementalBytes = crdt.DefaultCompactBytes

// textLockShards bounds the per-document locks. The map of documents is
// unbounded, so hashing into a fixed shard set keeps memory constant at the price
// of an occasional false share between two cells.
const textLockShards = 64

// textDocument is one loaded document plus what the caller needs to decide
// between a plain write, a warning and a rebuild.
type textDocument struct {
	doc *crdt.Doc
	// seeded reports that the document was built from the stored value rather
	// than from a persisted baseline, so the next persist has to write the whole
	// state instead of appending a delta.
	seeded bool
	// intact reports that the persisted baseline could be used as-is; a peer can
	// then be caught up incrementally.
	intact bool
	// reason is the degrade reason, empty for a healthy document.
	reason string
}

// textWarning renders one degrade reason as the sentence of the response
// warnings (spec D5.4).
func textWarning(reason string) string {
	switch reason {
	case TextSnapshotMissing:
		return "the text field had no CRDT baseline; the document was rebuilt from the stored value"
	case TextStateCorrupt:
		return "the stored CRDT state could not be read; the document was rebuilt from the stored value"
	case TextStateDiverged:
		return "the stored CRDT state disagreed with the stored value; the document was rebuilt from the stored value"
	case TextBaselineUnavailable:
		return "the update refers to content the server no longer holds; resync the field with text_state"
	default:
		return reason
	}
}

// lockText serializes the load-apply-write-append sequence of one document. The
// document is read, merged and written by three statements, so two concurrent
// updates of the same cell would otherwise merge against the same stale baseline
// and drop one of them. Different cells may share a shard; that only costs
// throughput, never correctness.
func (s *Service) lockText(key textKey) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key.String()))
	m := &s.textLocks[h.Sum32()%textLockShards]
	m.Lock()
	return m.Unlock
}

// shouldCompact applies the compaction thresholds of spec D5.3 to one delta log.
func (s *Service) shouldCompact(updates int, bytes int64) bool {
	return updates >= s.textCompactUpdates || bytes >= s.textCompactBytes
}

// alertTextDegraded records one degraded text document. The write still
// succeeds; the alert is what tells an operator that the character history of
// that cell was rebuilt.
func (s *Service) alertTextDegraded(ctx context.Context, tenantID string, key textKey, reason string) {
	s.log.WarnContext(ctx, "text document degraded",
		"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID, "reason", reason)
	s.alert.Emit(ctx, ports.AlertEvent{
		TenantID: tenantID, Level: "warn", Source: "collab.text_crdt",
		Summary: "a collaborative text document was rebuilt or could not be merged completely",
		Context: map[string]any{
			"table_id": key.TableID, "record_id": key.RecordID, "field_id": key.FieldID,
			"reason": reason,
		},
	})
}

// loadTextDoc loads the document of one cell from the baseline and its deltas.
// A document that cannot be trusted — no baseline, a decode failure, or a state
// that renders differently from records.data — is rebuilt from the stored value,
// because records.data is the derived text that is still correct (spec D5.5).
//
// The caller holds the document lock.
func (s *Service) loadTextDoc(ctx context.Context, tenantID string, key textKey, current string) (*textDocument, error) {
	state, err := s.store.loadText(ctx, key)
	if err != nil {
		return nil, err
	}
	out := &textDocument{}
	if state.Found {
		doc, openErr := crdt.Open(0, state.State)
		if openErr != nil {
			out.reason = TextStateCorrupt
			doc = nil
		}
		for _, delta := range state.Updates {
			if doc == nil {
				break
			}
			if applyErr := doc.ApplyUpdate(delta.Update); applyErr != nil {
				doc.Destroy()
				doc = nil
				out.reason = TextStateCorrupt
			}
		}
		if doc != nil && doc.Text() != current {
			doc.Destroy()
			doc = nil
			out.reason = TextStateDiverged
		}
		if doc != nil {
			out.doc, out.intact = doc, true
			return out, nil
		}
	} else {
		out.reason = TextSnapshotMissing
	}
	// Rebuild from the stored value. An empty cell has nothing to lose, so it is
	// a healthy new document, not a degraded one.
	out.doc = crdt.New(0)
	if current != "" {
		out.doc.Insert(0, current)
	}
	out.seeded = true
	if out.reason == TextSnapshotMissing && current == "" {
		out.reason = ""
		out.intact = true
	}
	if out.reason != "" && out.reason != TextSnapshotMissing {
		s.alertTextDegraded(ctx, tenantID, key, out.reason)
	}
	return out, nil
}

// currentText reads the stored text of one cell; a cell without a value is the
// empty string, which is what an empty document renders.
func currentText(record records.Record, fieldID string) (string, bool) {
	raw, present := record.Data[fieldID]
	if !present || raw == nil {
		return "", true
	}
	text, ok := raw.(string)
	return text, ok
}

// handleTextOp applies one character-level update of a text cell: load the
// document, integrate the update, render it, write the render back through the
// ordinary cell write (field permission, row predicate, record deletion and the
// sequence stay the write path's), then append the delta and compact when the
// log crosses the threshold.
//
// A document that cannot integrate the update falls back to the paragraph merge
// of the submitted text (spec D5.4), and the response says so.
func (s *session) handleTextOp(in opFrame, record records.Record, field data.Field, baseVersion int64) {
	opID := in.ID
	if omittedField(record, field.ID) {
		s.sendError(CodePermission, "the field is not readable", opID, nil)
		return
	}
	current, ok := currentText(record, field.ID)
	if !ok {
		s.sendError(CodeValidation, "the field does not hold text", opID, nil)
		return
	}
	key := textKey{TableID: s.tableID, RecordID: record.ID, FieldID: field.ID}
	unlock := s.svc.lockText(key)
	defer unlock()

	doc, err := s.svc.loadTextDoc(s.ctx, s.tenantID, key, current)
	if err != nil {
		s.sendError("internal.error", "internal server error", opID, nil)
		return
	}
	defer doc.doc.Destroy()
	if doc.reason == TextSnapshotMissing {
		s.svc.alertTextDegraded(s.ctx, s.tenantID, key, doc.reason)
	}
	if err := doc.doc.ApplyUpdate(in.TextUpdate); err != nil {
		s.sendError(CodeValidation, "text_update is not a valid Yjs update", opID, nil)
		return
	}
	value := doc.doc.Text()
	reason := doc.reason
	if doc.doc.Pending() > 0 && reason == "" {
		reason = TextBaselineUnavailable
	}
	report := &mergeReport{Conflicts: []mergeConflict{}}
	if reason != "" {
		report.Degraded = true
		report.DegradedReason = reason
		report.Warnings = []string{textWarning(reason)}
	}
	if reason == TextBaselineUnavailable {
		// The update referred to characters the server no longer holds: the peer
		// is stuck on a lineage that was rebuilt, and only a resync repairs it.
		s.svc.alertTextDegraded(s.ctx, s.tenantID, key, reason)
	}
	merged := false
	if reason != "" && in.Value != nil {
		// The update could not be placed; the submitted text can still be merged
		// paragraph by paragraph, which keeps the write instead of dropping it.
		fallback, legacy := s.svc.mergeText(s.ctx, record, field, baseVersion, in.Value)
		if text, isText := fallback.(string); legacy != nil && isText && !legacy.Degraded {
			value = text
			report.Conflicts = legacy.Conflicts
			report.ConflictCount = legacy.ConflictCount
			merged = true
		}
	}

	ctx := withMergeReport(s.ctx, report)
	if !merged {
		ctx = withTextBroadcast(ctx, &textBroadcast{RecordID: record.ID, FieldID: field.ID, Update: in.TextUpdate})
	}
	ctx, trace := withOpTrace(ctx)
	result, err := s.svc.record.ApplyCell(ctx, records.ApplyCellRequest{
		TableID: s.tableID, RecordID: in.RecordID, FieldID: in.FieldID,
		BaseVersion: baseVersion, Value: value, ActorID: s.userID,
		ClientOpID: opID, Mode: records.CellLWW,
	})
	if err != nil {
		s.sendOpError(opID, err)
		return
	}
	if merged {
		// The stored value did not come from the document, so the character
		// history must not be the baseline of the next merge.
		if err := s.svc.store.dropText(s.ctx, key); err != nil {
			s.svc.log.ErrorContext(s.ctx, "text document reset failed",
				"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID, "error", err)
		}
	} else if compacted, err := s.svc.store.saveText(s.ctx, key, result.Seq, in.TextUpdate,
		doc.doc.State(), doc.doc.StateVector(), doc.seeded, s.svc.shouldCompact, s.svc.now()); err != nil {
		// The rendered value is committed; only the character identity of this
		// update is lost. The next load sees the divergence, rebuilds from the
		// stored value and reports a degraded document. A client that retries the
		// same op id appends the delta again, because the insert is idempotent.
		s.svc.log.ErrorContext(s.ctx, "text update was not persisted",
			"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID, "error", err)
		s.svc.alert.Emit(s.ctx, ports.AlertEvent{
			TenantID: s.tenantID, Level: "error", Source: "collab.text_crdt",
			Summary: "a committed text update could not be appended to the CRDT log",
			Context: map[string]any{"table_id": key.TableID, "record_id": key.RecordID, "field_id": key.FieldID},
		})
	} else if compacted {
		s.svc.log.DebugContext(s.ctx, "text document compacted",
			"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID)
	}
	if !trace.published {
		stored, found, lookupErr := s.svc.store.lookupClientOp(s.ctx, s.tableID, s.userID, opID)
		if lookupErr == nil && found {
			s.enqueue(duplicateFrameOf(stored))
			return
		}
		if opID != "" {
			s.sendError("internal.error", "the operation was committed but not confirmed", opID, nil)
		}
	}
}

// handleTextState answers a catch-up request for one text cell: the update the
// peer is missing, or the whole document when it cannot be caught up
// incrementally. It writes nothing except the baseline of a document that had to
// be seeded, so the next update integrates against the same state the peer
// synced with.
func (s *session) handleTextState(in textStateFrame) {
	if in.RecordID == "" || in.FieldID == "" {
		s.sendError(CodeValidation, "text_state needs record_id and field_id", "", nil)
		return
	}
	scope, err := s.svc.record.ReadScope(s.ctx, s.tableID)
	if err != nil {
		s.sendOpError("", err)
		return
	}
	record, err := s.svc.record.GetRecordInScope(s.ctx, scope, in.RecordID)
	if err != nil {
		s.sendOpError("", err)
		return
	}
	field, known := fieldOf(scope.Fields, in.FieldID)
	if !known {
		s.sendError(CodeValidation, "field does not exist", "", map[string]any{"field_id": in.FieldID})
		return
	}
	if field.Type != fieldtype.Text {
		s.sendError(CodeValidation, "text_state requires a text field", "", map[string]any{"field_id": in.FieldID})
		return
	}
	if omittedField(record, field.ID) {
		s.sendError(CodePermission, "the field is not readable", "", nil)
		return
	}
	current, ok := currentText(record, field.ID)
	if !ok {
		s.sendError(CodeValidation, "the field does not hold text", "", nil)
		return
	}
	table, err := s.svc.data.GetTable(s.ctx, s.tableID)
	if err != nil {
		s.sendOpError("", err)
		return
	}
	key := textKey{TableID: s.tableID, RecordID: record.ID, FieldID: field.ID}
	unlock := s.svc.lockText(key)
	defer unlock()

	doc, err := s.svc.loadTextDoc(s.ctx, s.tenantID, key, current)
	if err != nil {
		s.sendError("internal.error", "internal server error", "", nil)
		return
	}
	defer doc.doc.Destroy()
	out := textSyncFrame{
		RecordID: record.ID, FieldID: field.ID, Update: []byte{},
		StateVector: doc.doc.StateVector(), Seq: table.Seq, Version: record.Version,
	}
	if doc.reason != "" {
		out.Warnings = []string{textWarning(doc.reason)}
	}
	switch {
	case len(in.StateVector) == 0 || !doc.intact:
		// No cursor to diff against, or a document the server had to rebuild:
		// only the whole state is an honest answer.
		out.Type = FrameTextSnapshot
		out.Update = doc.doc.State()
	default:
		diff, diffErr := doc.doc.Diff(in.StateVector)
		if diffErr != nil {
			s.sendError(CodeValidation, "state_vector is not a valid Yjs state vector", "", nil)
			return
		}
		out.Type = FrameTextUpdate
		out.Update = diff
		if len(diff) > maxTextIncrementalBytes {
			out.Type = FrameTextSnapshot
			out.Update = doc.doc.State()
		}
	}
	if doc.seeded {
		if err := s.svc.store.seedText(s.ctx, key, doc.doc.State(), doc.doc.StateVector(), table.Seq, s.svc.now()); err != nil {
			s.svc.log.ErrorContext(s.ctx, "text baseline was not persisted",
				"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID, "error", err)
		}
	}
	s.enqueue(out)
}
