package records

import (
	"context"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

// WarningRelationValuesNotPreviewed is the code of the one warning a dry run
// adds for a table with relation fields. It is a warning, not an error: the
// record can still be acceptable, the dry run just cannot say what the derived
// relation value will be, because that value is what the edge table says after
// the write has maintained it.
const WarningRelationValuesNotPreviewed = "warning.relation_values_not_previewed"

// ValidateWrite is the dry run of a record create: it is the one write path in
// ModePreview, so it answers the same validation, unique-value, row-scope and
// limit decisions as the real create without writing anything.
//
// A validation problem is reported in the 200 body (the dry run always answers
// 200 for "this record is not acceptable"), while a resource limit is the
// write's own typed rejection and is returned as such: a limit is not a
// statement about the record, and the client that asked "can I create this?"
// must see the same limit.error the write would raise.
//
// Warnings report the decisions this dry run could not make. They are always
// present so a client reads one shape for every table, and they never change
// the verdict: valid stays true for a record the real write accepts.
func (s *Service) ValidateWrite(ctx context.Context, tableID string, in RecordWrite) (ValidateResult, error) {
	sess, err := s.previewSession(ctx, tableID, policy.PermRecordCreate)
	if err != nil {
		return ValidateResult{}, err
	}
	warnings := previewWarnings(sess)
	_, err = sess.apply(ctx, writeRequest{Mode: ModePreview, Values: in.Data})
	if err == nil {
		return ValidateResult{Valid: true, Errors: []map[string]any{}, Warnings: warnings}, nil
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
	return ValidateResult{Valid: false, Errors: []map[string]any{entry}, Warnings: warnings}, nil
}

// previewWarnings reports what the dry run could not evaluate for this table.
// The only such decision is relation derivation: step 6 of apply needs the
// write transaction that maintains the edges, so a preview skips it and says
// so instead of guessing. Constraints that read a derived value (a row
// predicate on a relation cell above all) are therefore outside the dry run's
// coverage, which the message states.
func previewWarnings(sess *writeSession) []map[string]any {
	warnings := []map[string]any{}
	if !sess.hasRelationFields() {
		return warnings
	}
	return append(warnings, map[string]any{
		"code": WarningRelationValuesNotPreviewed,
		"message": "derived relation values are not previewed: the dry run writes no relation edge, " +
			"so the stored value is derived by the real write only; constraints that depend on a " +
			"derived relation value are not covered by the dry run",
	})
}
