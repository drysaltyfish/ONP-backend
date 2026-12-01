package collab

import (
	"context"

	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/records"
)

// TextBroadcastUnmatched reports a character-level update the broadcast could
// not place on its own cell. The frame goes out without it, so the peers only
// receive the rendered value and have to resync; the document of the cell is
// dropped for that reason and the alert says so.
const TextBroadcastUnmatched = "broadcast_unmatched"

// Publish implements records.Publisher: it fans the committed operations out to
// the subscribers of their tables, in sequence order. A subscriber that cannot
// keep up makes the call fail so the record path marks the operation failed and
// alerts; the write itself is already committed and is caught up by resume.
//
// The hints are the facts about the write that the committed event cannot
// carry — the arbitration report of a text write and its character-level
// update. They are an explicit argument of the interface instead of values
// stored in the context: a caller cannot forget one without failing to compile,
// and "what does this broadcast carry" is answered by a type.
func (s *Service) Publish(ctx context.Context, events []records.Event, hints records.BroadcastHints) error {
	report, _ := hints.MergeReport.(*MergeReport)
	attached := false
	var firstErr error
	for _, ev := range events {
		frame, err := s.frameOf(ev, report)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if applied, ok := frame.(opAppliedFrame); ok && len(hints.TextUpdate) > 0 {
			if hints.TextRecordID == ev.RecordID && hints.TextFieldID == ev.FieldID {
				applied.TextUpdate = hints.TextUpdate
				frame = applied
				attached = true
			}
		}
		data, err := encode(frame)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := s.submit(ev.TableID, ev.Seq, data); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(hints.TextUpdate) > 0 && !attached {
		// The update belongs to no event of this batch: the subscribers cannot
		// integrate it, so they are told to resync instead of being left on two
		// different lineages without a trace.
		s.unmatchedTextUpdate(ctx, events, hints)
	}
	return firstErr
}

// unmatchedTextUpdate reports a character update that no frame of the batch
// could carry. The stored document stops being the baseline of the cell — the
// rendered value is what the peers get — so it is dropped and the next
// operation seeds a new one from records.data.
func (s *Service) unmatchedTextUpdate(ctx context.Context, events []records.Event, hints records.BroadcastHints) {
	tableID := ""
	if len(events) > 0 {
		tableID = events[0].TableID
	}
	key := textKey{TableID: tableID, RecordID: hints.TextRecordID, FieldID: hints.TextFieldID}
	if err := s.store.dropText(ctx, key); err != nil {
		s.log.ErrorContext(ctx, "text document reset failed",
			"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID, "error", err)
	}
	s.log.WarnContext(ctx, "text update was not attached to a broadcast frame",
		"table_id", key.TableID, "record_id", key.RecordID, "field_id", key.FieldID,
		"update_bytes", len(hints.TextUpdate))
	s.alert.Emit(ctx, ports.AlertEvent{
		TenantID: reqctx.TenantID(ctx), Level: "warn", Source: "collab.text_crdt",
		Summary: "a text update could not be attached to its broadcast; the peers must resync",
		Context: map[string]any{
			"table_id": key.TableID, "record_id": key.RecordID, "field_id": key.FieldID,
			"reason": TextBroadcastUnmatched,
		},
	})
}

// frameOf renders one committed operation as its protocol frame.
func (s *Service) frameOf(ev records.Event, report *MergeReport) (any, error) {
	switch ev.Kind {
	case records.OpCellWrite:
		return opAppliedFrame{
			Type: FrameOpApplied, Seq: ev.Seq, RecordID: ev.RecordID, FieldID: ev.FieldID,
			Value: ev.Value, PreviousValue: ev.Before, Overwritten: ev.Overwritten,
			Version: ev.Version, ActorID: ev.ActorID, OpID: ev.ClientOpID,
			MergeReport: report, At: ev.At,
		}, nil
	case records.OpRecordDeleted:
		return recordEventFrame{
			Type: FrameRecordDeleted, Seq: ev.Seq, RecordID: ev.RecordID,
			Version: ev.Version, ActorID: ev.ActorID, At: ev.At,
		}, nil
	case records.OpRecordRestored:
		return recordEventFrame{
			Type: FrameRecordRestored, Seq: ev.Seq, RecordID: ev.RecordID,
			Version: ev.Version, ActorID: ev.ActorID, At: ev.At,
		}, nil
	default:
		return nil, errUnsupportedEvent(ev.Kind)
	}
}

// frameOfStored renders one operations-log row for a resume chunk.
func frameOfStored(op storedOp) any {
	switch op.Kind {
	case records.OpRecordDeleted:
		return recordEventFrame{Type: FrameRecordDeleted, Seq: op.Seq, RecordID: op.RecordID,
			Version: op.ResultVersion, ActorID: op.ActorID, At: op.At}
	case records.OpRecordRestored:
		return recordEventFrame{Type: FrameRecordRestored, Seq: op.Seq, RecordID: op.RecordID,
			Version: op.ResultVersion, ActorID: op.ActorID, At: op.At}
	default:
		return opAppliedFrame{
			Type: FrameOpApplied, Seq: op.Seq, RecordID: op.RecordID, FieldID: op.FieldID,
			Value: op.After, PreviousValue: op.Before,
			Overwritten: op.BaseVersion+1 != op.ResultVersion,
			Version:     op.ResultVersion, ActorID: op.ActorID, OpID: op.ClientOpID, At: op.At,
		}
	}
}

// duplicateFrameOf renders the replay of an already applied operation: no new
// sequence, no new version, no second broadcast.
func duplicateFrameOf(op storedOp) opAppliedFrame {
	frame := frameOfStored(op)
	if applied, ok := frame.(opAppliedFrame); ok {
		applied.Duplicate = true
		return applied
	}
	return opAppliedFrame{
		Type: FrameOpApplied, Seq: op.Seq, RecordID: op.RecordID, FieldID: op.FieldID,
		Value: op.After, PreviousValue: op.Before, Version: op.ResultVersion,
		ActorID: op.ActorID, OpID: op.ClientOpID, Duplicate: true, At: op.At,
	}
}

// errUnsupportedEvent reports an operation kind the protocol has no frame for.
type errUnsupportedEvent string

func (e errUnsupportedEvent) Error() string {
	return "collab: no frame for operation kind " + string(e)
}
