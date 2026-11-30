package collab

import (
	"context"

	"github.com/bitnp/onp-backend/internal/records"
)

// mergeReportContext carries the transient merge report from the session that
// arbitrated a cell write to the publisher that renders the broadcast frame.
// records calls Publish with context.WithoutCancel, so the value survives the
// commit, and every write has its own context, so concurrent writes cannot
// exchange reports.
type mergeReportContext struct{}

// opTraceContext carries the pointer a write sets when the publisher delivered
// its operation. It distinguishes "already broadcast" from "this delivery was
// a replay that allocated nothing".
type opTraceContext struct{}

type opTrace struct{ published bool }

// withMergeReport attaches the merge report to the write context.
func withMergeReport(ctx context.Context, report *mergeReport) context.Context {
	if report == nil {
		return ctx
	}
	return context.WithValue(ctx, mergeReportContext{}, report)
}

func mergeReportOf(ctx context.Context) *mergeReport {
	report, _ := ctx.Value(mergeReportContext{}).(*mergeReport)
	if report == nil {
		return nil
	}
	copied := *report
	return &copied
}

func withOpTrace(ctx context.Context) (context.Context, *opTrace) {
	trace := &opTrace{}
	return context.WithValue(ctx, opTraceContext{}, trace), trace
}

func opTraceOf(ctx context.Context) *opTrace {
	trace, _ := ctx.Value(opTraceContext{}).(*opTrace)
	return trace
}

// Publish implements records.Publisher: it fans the committed operations out to
// the subscribers of their tables, in sequence order. A subscriber that cannot
// keep up makes the call fail so the record path marks the operation failed and
// alerts; the write itself is already committed and is caught up by resume.
func (s *Service) Publish(ctx context.Context, events []records.Event) error {
	var firstErr error
	for _, ev := range events {
		frame, err := s.frameOf(ev, mergeReportOf(ctx))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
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
	if trace := opTraceOf(ctx); trace != nil {
		trace.published = true
	}
	return firstErr
}

// frameOf renders one committed operation as its protocol frame.
func (s *Service) frameOf(ev records.Event, report *mergeReport) (any, error) {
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
