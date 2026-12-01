package collab

import (
	"context"
	"hash/fnv"

	"github.com/bitnp/onp-backend/internal/crdt"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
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

// BaselineStatus is the state of the stored document one text write arbitrated
// against. Intact false means the document had to be rebuilt from the rendered
// value, and Reason says why (one of the Text* degrade reasons).
type BaselineStatus struct {
	Intact bool
	Reason string
}

// textRequest is one text cell write as the text module needs it.
//
// The caller does not pass the record it read: the module reads the record
// itself, after it holds the document lock, because the current value and the
// document have to describe the same instant. A snapshot read before the lock
// may already be stale, and judging the document against it rebuilds the cell
// from an old value and drops the increment that arrived in between.
type textRequest struct {
	TableID     string
	RecordID    string
	FieldID     string
	BaseVersion int64
	// Update is the character-level update of a text op; nil for a whole-value
	// write.
	Update []byte
	// StateVector is part of the description of a text write; the write path
	// does not need it (text_state does).
	StateVector []byte
	ClientOpID  string
	ActorID     string
	// Value is the client's rendered text. It is used only to fall back to the
	// paragraph merge when the document cannot integrate the update.
	Value any
}

// textResult is what one text write produced. MergeReport and Baseline are facts
// the caller must know (whether to warn, whether the peers have to resync); they
// used to be hidden in the write context.
type textResult struct {
	// Update is the increment for the other peers; nil when the stored value did
	// not come from the document.
	Update      []byte
	Rendered    string
	MergeReport *MergeReport
	Baseline    BaselineStatus
	// Seq is the sequence the write allocated, 0 for a replayed duplicate.
	Seq int64
}

// applyText is the one entry that arbitrates a text cell write:
//
//	lock the document → re-read the record → decide the baseline → apply the
//	update → render → write the value back → persist or drop the delta.
//
// None of that sequence belongs to the caller: it cannot hand in a snapshot of
// the record, and it cannot skip the re-read (deletion test: deleting the
// caller's read leaves exactly one read, inside the lock). The transaction
// belongs to records.ApplyCell — the collaboration channel has no SQL write path
// — and the lock is the in-process lock of one document, which is what
// serializes the load-apply-write-append sequence on one instance (ADR-0002).
func (s *Service) applyText(ctx context.Context, req textRequest) (textResult, error) {
	key := textKey{TableID: req.TableID, RecordID: req.RecordID, FieldID: req.FieldID}
	unlock := s.lockText(key)
	defer unlock()

	// The read repeats here on purpose: the scope and the record are re-read
	// under the lock, so `current` and the document are the same instant.
	scope, err := s.record.ReadScope(ctx, req.TableID)
	if err != nil {
		// A text cell cannot be arbitrated without its current value. Degrading
		// to a whole-cell overwrite is what silently drops a paragraph, so the
		// read failure is the operation's failure.
		return textResult{}, err
	}
	field, known := fieldOf(scope.Fields, req.FieldID)
	if !known {
		return textResult{}, errs.Invalid("field does not exist")
	}
	record, err := s.record.GetRecordInScope(ctx, scope, req.RecordID)
	if err != nil {
		return textResult{}, err
	}
	if omittedField(record, field.ID) {
		return textResult{}, errs.Forbidden(CodePermission, "the field is not readable")
	}
	current, ok := currentText(record, field.ID)
	if !ok {
		return textResult{}, errs.Invalid("the field does not hold text")
	}
	tenantID := reqctx.TenantID(ctx)
	doc, err := s.loadTextDoc(ctx, tenantID, key, current)
	if err != nil {
		return textResult{}, db.Classify(err)
	}
	defer doc.doc.Destroy()
	if doc.reason == TextSnapshotMissing {
		s.alertTextDegraded(ctx, tenantID, key, doc.reason)
	}
	if len(req.Update) > 0 {
		if applyErr := doc.doc.ApplyUpdate(req.Update); applyErr != nil {
			return textResult{}, errs.Invalid("text_update is not a valid Yjs update")
		}
	}
	rendered := doc.doc.Text()
	reason := doc.reason
	if doc.doc.Pending() > 0 && reason == "" {
		reason = TextBaselineUnavailable
	}
	report := &MergeReport{Conflicts: []MergeConflict{}}
	if reason != "" {
		report.Degraded = true
		report.DegradedReason = reason
		report.Warnings = []string{textWarning(reason)}
	}
	if reason == TextBaselineUnavailable {
		// The update referred to characters the server no longer holds: the peer
		// is stuck on a lineage that was rebuilt, and only a resync repairs it.
		s.alertTextDegraded(ctx, tenantID, key, reason)
	}
	merged := false
	if reason != "" && req.Value != nil {
		// The update could not be placed; the submitted text can still be merged
		// paragraph by paragraph, which keeps the write instead of dropping it.
		fallback, legacy := s.mergeText(ctx, record, field, req.BaseVersion, req.Value)
		if text, isText := fallback.(string); legacy != nil && isText && !legacy.Degraded {
			// The paragraph merge keeps the write; the document stays degraded,
			// so the report keeps its reason and warnings and only the conflict
			// list comes from the merge.
			rendered = text
			report.Conflicts = legacy.Conflicts
			report.ConflictCount = legacy.ConflictCount
			merged = true
		}
	}
	// The increment is for the peers only when the stored value came from the
	// document; a paragraph-merged value has no shared lineage to send.
	increment := req.Update
	if merged {
		increment = nil
	}
	cell, err := s.record.ApplyCell(ctx, records.ApplyCellRequest{
		TableID: req.TableID, RecordID: req.RecordID, FieldID: req.FieldID,
		BaseVersion: req.BaseVersion, Value: rendered, ActorID: req.ActorID,
		ClientOpID: req.ClientOpID, Mode: records.CellLWW,
		Broadcast: records.BroadcastHints{
			MergeReport: report, TextUpdate: increment,
			TextRecordID: record.ID, TextFieldID: field.ID,
		},
	})
	if err != nil {
		return textResult{}, err
	}
	if merged {
		// The stored value did not come from the document, so the character
		// history must not be the baseline of the next merge.
		if dropErr := s.store.dropText(ctx, key); dropErr != nil {
			s.log.ErrorContext(ctx, "text document reset failed",
				"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID, "error", dropErr)
		}
	} else if compacted, saveErr := s.store.saveText(ctx, key, cell.Seq, req.Update,
		doc.doc.State(), doc.doc.StateVector(), doc.seeded, s.shouldCompact, s.now()); saveErr != nil {
		// The rendered value is committed; only the character identity of this
		// update is lost. The next load sees the divergence, rebuilds from the
		// stored value and reports a degraded document. A client that retries the
		// same op id appends the delta again, because the insert is idempotent.
		s.log.ErrorContext(ctx, "text update was not persisted",
			"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID, "error", saveErr)
		s.alert.Emit(ctx, ports.AlertEvent{
			TenantID: tenantID, Level: "error", Source: "collab.text_crdt",
			Summary: "a committed text update could not be appended to the CRDT log",
			Context: map[string]any{"table_id": key.TableID, "record_id": key.RecordID, "field_id": key.FieldID},
		})
	} else if compacted {
		s.log.DebugContext(ctx, "text document compacted",
			"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID)
	}
	return textResult{
		Update: increment, Rendered: rendered, MergeReport: report,
		Baseline: BaselineStatus{Intact: doc.intact, Reason: doc.reason}, Seq: cell.Seq,
	}, nil
}

// handleTextOp applies one character-level update of a text cell through
// applyText. The write belongs to the module; the session only answers the
// initiator when the broadcast did not.
func (s *session) handleTextOp(in opFrame, baseVersion int64) {
	result, err := s.svc.applyText(s.ctx, textRequest{
		TableID: s.tableID, RecordID: in.RecordID, FieldID: in.FieldID,
		BaseVersion: baseVersion, Update: in.TextUpdate, ClientOpID: in.ID,
		ActorID: s.userID, Value: in.Value,
	})
	if err != nil {
		s.sendOpError(in.ID, err)
		return
	}
	s.confirmUnpublished(in.ID, result.Seq)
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
