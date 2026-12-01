package records

import (
	"context"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

// ValidateWrite is the dry run of a record create: it reuses the exact same
// normalizer and the same unique and row checks, but persists nothing, writes
// no operation or audit entry and does not touch the table sequence.
func (s *Service) ValidateWrite(ctx context.Context, tableID string, in RecordWrite) (ValidateResult, error) {
	sub, table, set, desc, err := s.readContext(ctx, tableID, policy.PermRecordCreate)
	if err != nil {
		return ValidateResult{}, err
	}
	writable := make(map[string]struct{}, len(desc.WritableFields))
	for _, fieldID := range desc.WritableFields {
		writable[fieldID] = struct{}{}
	}
	normalizer := &normalizer{
		registry:  s.registry,
		set:       set,
		writable:  writable,
		textLimit: s.textLimit(sub.TenantID),
	}
	normalized, err := normalizer.normalize(ctx, s.pool, sub.TenantID, in.Data)
	if err != nil {
		return ValidateResult{}, err
	}
	// The dry run runs the same database-backed value check as the real write,
	// outside any transaction.
	check, err := s.prepareFieldValues(ctx, table, set.list)
	if err != nil {
		return ValidateResult{}, err
	}
	result := ValidateResult{Valid: true, Errors: []map[string]any{}}
	add := func(code, message string, fields []map[string]any) {
		result.Valid = false
		entry := map[string]any{"code": code, "message": message}
		if len(fields) > 0 {
			entry["details"] = map[string]any{"fields": fields}
		}
		result.Errors = append(result.Errors, entry)
	}
	if len(normalized.ReadOnly) > 0 {
		ids := sortedCopy(normalized.ReadOnly)
		add("field.readonly", "server-assigned fields are read-only", nil)
		result.Errors[len(result.Errors)-1]["details"] = map[string]any{"fields": ids}
	}
	if len(normalized.Forbidden) > 0 {
		forbidden := policy.FieldForbidden(sortedCopy(normalized.Forbidden))
		add(forbidden.Code, forbidden.Message, nil)
		result.Errors[len(result.Errors)-1]["details"] = forbidden.Details
	}
	if len(normalized.Diagnostics) > 0 {
		add("validation.invalid", "record is invalid", normalized.Diagnostics)
	}
	if diags := checkRequired(set, normalized.Values, true); len(diags) > 0 {
		add("validation.invalid", "required fields are missing", diags)
	}
	// The row scope and the unique constraint read the current database, so the
	// dry run reports the same conflicts the real write would hit.
	cellData := make(map[string]any, len(normalized.Values))
	for fieldID, value := range normalized.Values {
		cellData[fieldID] = value
	}
	if check != nil && len(cellData) > 0 &&
		len(normalized.Diagnostics) == 0 && len(normalized.ReadOnly) == 0 && len(normalized.Forbidden) == 0 {
		if err := check.Validate(ctx, s.pool, sub.TenantID, table.ID, cellData); err != nil {
			typed, ok := errs.As(err)
			if !ok {
				return ValidateResult{}, err
			}
			entry := map[string]any{"code": typed.Code, "message": typed.Message}
			if len(typed.Details) > 0 {
				entry["details"] = typed.Details
			}
			result.Valid = false
			result.Errors = append(result.Errors, entry)
		}
	}
	if len(normalized.Diagnostics) == 0 && len(normalized.ReadOnly) == 0 && len(normalized.Forbidden) == 0 {
		if !matchesPredicate(s.registry, set.byID, cellData, desc.RowPredicate) {
			rowForbidden := policy.RowForbidden()
			add(rowForbidden.Code, rowForbidden.Message, nil)
		}
		for fieldID, value := range normalized.Values {
			field, known := set.byID[fieldID]
			if !known || !field.Unique {
				continue
			}
			canonical, ok := data.CanonicalUniqueValue(s.registry, field, value)
			if !ok {
				continue
			}
			owner, err := uniqueRecordID(ctx, s.pool, table.ID, field.ID, data.UniqueValueHash(canonical))
			if err != nil {
				return ValidateResult{}, err
			}
			if owner != "" {
				add("validation.duplicate_value", "the field already contains this value", []map[string]any{
					fieldDiagnostic(fieldID, "value is already used by record "+owner),
				})
			}
		}
	}
	return result, nil
}
