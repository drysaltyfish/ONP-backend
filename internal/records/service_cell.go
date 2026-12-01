package records

import (
	"context"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
)

// ApplyCell is the single cell write. Strict mode rejects a stale base version
// (the REST update path); lww mode writes while the record exists and reports
// the value it overwrote (the collaboration channel, ADR-0002).
//
// It is the one-cell entry of the write path: validation, unique values, the
// row scope, the sequence, the operation and the audit entry all run through
// the same writeRecord as a whole-record write. The idempotency lookup of the
// client operation is part of that transaction, so a repeated delivery replays
// the committed write instead of failing on the unique index of the log.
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
		// The collaboration channel authenticates the connection itself and passes
		// the acting user explicitly; the write path still resolves that user's
		// grants from the request context.
		ctx = reqctx.WithUserID(ctx, req.ActorID)
	}
	if _, err := s.subject(ctx); err != nil {
		return ApplyCellResult{}, err
	}
	var (
		out      ApplyCellResult
		captured *writeSession
	)
	err := s.runWrite(ctx, req.TableID, policy.PermRecordUpdate, func(sess *writeSession) error {
		captured = sess
		// The broadcast facts of this write travel with the request: the
		// publisher renders them into the frame (no context value).
		sess.hints = req.Broadcast
		result, err := sess.apply(ctx, writeRequest{
			Mode: ModeLWW, RecordID: req.RecordID,
			Values:   map[string]any{req.FieldID: req.Value},
			Expected: &req.BaseVersion,
			Cell: &cellWrite{
				FieldID: req.FieldID, ClientOpID: req.ClientOpID,
				StrictVersion: mode == CellStrict,
			},
			Audit: cellAudit(sess, req, mode),
		})
		if err != nil {
			return err
		}
		if result.Duplicate != nil {
			// A repeated delivery allocates neither a version nor a sequence number.
			out = cellResultOf(*result.Duplicate)
			return nil
		}
		out = ApplyCellResult{
			TableID: sess.table.ID, RecordID: result.Record.ID, FieldID: req.FieldID,
			Value: result.Changed[req.FieldID], PreviousValue: result.Previous[req.FieldID],
			Overwritten: result.Overwritten, BaseVersion: req.BaseVersion, Version: result.Record.Version,
		}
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

// cellAudit is the record.update entry a cell write appends. The collaboration
// channel overwrites without a conflict, so the value it replaced has to stay
// auditable (spec.md §8, ticket 10).
func cellAudit(sess *writeSession, req ApplyCellRequest, mode CellMode) *writeAudit {
	return &writeAudit{
		Action: "record.update",
		Before: func(res writeResult) any {
			summary := map[string]any{
				"table_id": sess.table.ID, "record_id": res.Record.ID,
				"fields": []string{req.FieldID}, "version": res.OldVersion,
			}
			if mode == CellLWW {
				summary["previous_value"] = res.Previous[req.FieldID]
			}
			return summary
		},
		After: func(res writeResult) any {
			summary := map[string]any{
				"table_id": sess.table.ID, "record_id": res.Record.ID,
				"fields": []string{req.FieldID}, "version": res.Record.Version,
			}
			if mode == CellLWW {
				summary["value"] = res.Changed[req.FieldID]
			}
			return summary
		},
	}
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
