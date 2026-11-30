package records

import (
	"context"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

// BatchCreate creates up to limit.batch_size records in one transaction: every
// record commits or the whole batch rolls back with the index of the first
// rejected item.
func (s *Service) BatchCreate(ctx context.Context, tableID string, in BatchCreateInput) (BatchResult, error) {
	if err := s.checkBatch(ctx, len(in.Records)); err != nil {
		return BatchResult{}, err
	}
	var out BatchResult
	err := s.runWrite(ctx, tableID, policy.PermRecordCreate, func(sess *writeSession) error {
		if err := sess.preallocateAutoNumbers(ctx, len(in.Records)); err != nil {
			return err
		}
		result := BatchResult{Succeeded: true, Results: make([]BatchResultItem, 0, len(in.Records))}
		for index, item := range in.Records {
			record, err := sess.createOne(ctx, item.Data)
			if err != nil {
				return errBatchItem(index, err)
			}
			rendered := sess.render(record)
			result.Results = append(result.Results, BatchResultItem{Index: index, Status: StatusOK, Record: &rendered})
			result.Applied++
		}
		sess.respond(http.StatusOK, result)
		out = result
		return nil
	})
	if err != nil {
		return BatchResult{}, err
	}
	return out, nil
}

// BatchUpdate updates up to limit.batch_size records in one transaction. Every
// item carries its own version, so a stale item rolls the whole batch back.
func (s *Service) BatchUpdate(ctx context.Context, tableID string, in BatchUpdateInput) (BatchResult, error) {
	if err := s.checkBatch(ctx, len(in.Records)); err != nil {
		return BatchResult{}, err
	}
	var out BatchResult
	err := s.runWrite(ctx, tableID, policy.PermRecordUpdate, func(sess *writeSession) error {
		result := BatchResult{Succeeded: true, Results: make([]BatchResultItem, 0, len(in.Records))}
		for index, item := range in.Records {
			if item.ID == "" {
				return errBatchItem(index, errValidation("id is required", []map[string]any{
					fieldDiagnostic("id", "id is required"),
				}))
			}
			record, err := sess.updateOne(ctx, item.ID, item.Data, item.Version)
			if err != nil {
				return errBatchItem(index, err)
			}
			rendered := sess.render(record)
			result.Results = append(result.Results, BatchResultItem{Index: index, Status: StatusOK, Record: &rendered})
			result.Applied++
		}
		sess.respond(http.StatusOK, result)
		out = result
		return nil
	})
	if err != nil {
		return BatchResult{}, err
	}
	return out, nil
}

// BatchDelete soft deletes up to limit.batch_size records in one transaction.
// Duplicate IDs are deduplicated before the batch runs.
func (s *Service) BatchDelete(ctx context.Context, tableID string, in BatchDeleteInput) (BatchResult, error) {
	ids := dedupeIDs(in.IDs)
	if err := s.checkBatch(ctx, len(ids)); err != nil {
		return BatchResult{}, err
	}
	var out BatchResult
	err := s.runWrite(ctx, tableID, policy.PermRecordDelete, func(sess *writeSession) error {
		result := BatchResult{Succeeded: true, Results: make([]BatchResultItem, 0, len(ids))}
		for index, id := range ids {
			record, _, err := sess.deleteOne(ctx, id, nil)
			if err != nil {
				return errBatchItem(index, err)
			}
			item := BatchResultItem{Index: index, Status: StatusOK}
			if record.ID != "" {
				rendered := sess.render(record)
				item.Record = &rendered
			}
			result.Results = append(result.Results, item)
			result.Applied++
		}
		sess.respond(http.StatusOK, result)
		out = result
		return nil
	})
	if err != nil {
		return BatchResult{}, err
	}
	return out, nil
}

// checkBatch resolves the caller's tenant and enforces limit.batch_size before
// the transaction opens.
func (s *Service) checkBatch(ctx context.Context, size int) error {
	if size == 0 {
		return errValidation("the batch is empty", []map[string]any{
			fieldDiagnostic("records", "at least one item is required"),
		})
	}
	sub, err := s.subject(ctx)
	if err != nil {
		return err
	}
	return s.checkBatchSize(sub.TenantID, size)
}

// dedupeIDs removes repeated IDs while preserving the first occurrence order.
func dedupeIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

var _ = errs.As
