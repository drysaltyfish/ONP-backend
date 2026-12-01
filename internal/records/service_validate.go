package records

import (
	"context"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

// ValidateWrite is the dry run of a record create: it is the one write path in
// ModePreview, so it answers the same validation, unique-value, row-scope and
// limit decisions as the real create without writing anything.
//
// A validation problem is reported in the 200 body (the dry run always answers
// 200 for "this record is not acceptable"), while a resource limit is the
// write's own typed rejection and is returned as such: a limit is not a
// statement about the record, and the client that asked "can I create this?"
// must see the same limit.error the write would raise.
func (s *Service) ValidateWrite(ctx context.Context, tableID string, in RecordWrite) (ValidateResult, error) {
	sess, err := s.previewSession(ctx, tableID, policy.PermRecordCreate)
	if err != nil {
		return ValidateResult{}, err
	}
	_, err = sess.apply(ctx, writeRequest{Mode: ModePreview, Values: in.Data})
	if err == nil {
		return ValidateResult{Valid: true, Errors: []map[string]any{}}, nil
	}
	typed, ok := errs.As(err)
	if !ok {
		return ValidateResult{}, err
	}
	if strings.HasPrefix(typed.Code, "limit.") {
		return ValidateResult{}, err
	}
	entry := map[string]any{"code": typed.Code, "message": typed.Message}
	if len(typed.Details) > 0 {
		entry["details"] = typed.Details
	}
	return ValidateResult{Valid: false, Errors: []map[string]any{entry}}, nil
}
