package data

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// conversionResult is the outcome of converting the stored values of a field
// to a new definition.
type conversionResult struct {
	// Options is the target option list, extended by the options the
	// conversion created for a text-to-select change.
	Options []fieldtype.Option
	IDs     []string
	Values  []string
	// Conflicts lists the first record IDs whose value cannot be converted.
	Conflicts []string
}

// convertFieldValues converts every stored value of a field to the target
// definition. It never writes: the caller reports the conflicts or applies the
// result inside its transaction.
func (s *Service) convertFieldValues(ctx context.Context, q db.Querier, current, target Field) (conversionResult, error) {
	raw, rawErr := recordsWithField(ctx, q, current.TableID, current.ID)
	stored, err := db.One("field", raw, rawErr)
	if err != nil {
		return conversionResult{}, err
	}
	options := make([]fieldtype.Option, len(target.Options))
	copy(options, target.Options)
	byName := make(map[string]string, len(options))
	for _, option := range options {
		byName[strings.ToLower(option.Name)] = option.ID
	}
	optionLimit := s.optionLimit(target.TenantID)
	optionFor := func(label string) (string, error) {
		key := strings.ToLower(label)
		if id, ok := byName[key]; ok {
			return id, nil
		}
		if len(options) >= optionLimit {
			return "", errOptionLimit(int64(len(options)+1), int64(optionLimit))
		}
		id := s.ids.New()
		options = append(options, fieldtype.Option{ID: id, Name: label})
		byName[key] = id
		return id, nil
	}
	convertCtx := fieldtype.ConvertContext{
		SourceProperty: current.Property, TargetProperty: target.Property,
		SourceOptions: current.Options, TargetOptions: options, OptionFor: optionFor,
	}
	result := conversionResult{}
	for _, value := range stored {
		var decoded any
		if err := json.Unmarshal([]byte(value.Raw), &decoded); err != nil {
			addConflict(&result, value.RecordID)
			continue
		}
		converted, err := s.registry.ConvertValue(current.Type, decoded, target.Type, convertCtx)
		if err != nil {
			// A limit breach surfaces as a typed API error; value-level
			// failures are collected as conflicts of this record.
			var apiErr *errs.Error
			if errors.As(err, &apiErr) {
				return conversionResult{}, apiErr
			}
			addConflict(&result, value.RecordID)
			continue
		}
		normalized, err := s.registry.NormalizeValue(target.Type,
			fieldtype.ValueContext{Property: target.Property, Options: options}, converted)
		if err != nil {
			addConflict(&result, value.RecordID)
			continue
		}
		encoded, err := json.Marshal(normalized)
		if err != nil {
			return conversionResult{}, errs.Internal(err)
		}
		result.IDs = append(result.IDs, value.RecordID)
		result.Values = append(result.Values, string(encoded))
	}
	result.Options = options
	return result, nil
}

func addConflict(result *conversionResult, recordID string) {
	if len(result.Conflicts) < maxConversionIDs {
		result.Conflicts = append(result.Conflicts, recordID)
	}
}

// rewriteValues applies a conversion result to the stored records.
func rewriteValues(ctx context.Context, q db.Querier, fieldID string, result conversionResult) error {
	return rewriteRecordValues(ctx, q, fieldID, result.IDs, result.Values)
}

// --- unique values ---

// CanonicalUniqueValue normalizes a cell value and renders the text stored in
// the unique helper table. Empty and missing values do not participate in the
// unique constraint, so they report ok=false.
func CanonicalUniqueValue(registry *fieldtype.Registry, field Field, raw any) (string, bool) {
	if raw == nil {
		return "", false
	}
	normalized, err := registry.NormalizeValue(field.Type, field.ValueContext(), raw)
	if err != nil || normalized == nil {
		return "", false
	}
	return uniqueText(normalized)
}

// uniqueText renders a normalized value as the comparing text of the unique
// helper table: numbers lose trailing zeros, dates are UTC, select values are
// option IDs and text stays byte-for-byte case sensitive.
func uniqueText(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		if typed == "" {
			return "", false
		}
		return typed, true
	case bool:
		if typed {
			return "true", true
		}
		return "false", true
	case int64:
		return strconv.FormatInt(typed, 10), true
	case int:
		return strconv.Itoa(typed), true
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64), true
	case []string:
		if len(typed) == 0 {
			return "", false
		}
		return strings.Join(typed, ","), true
	case []any:
		if len(typed) == 0 {
			return "", false
		}
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			rendered, ok := uniqueText(item)
			if !ok {
				return "", false
			}
			parts = append(parts, rendered)
		}
		return strings.Join(parts, ","), true
	default:
		return "", false
	}
}

// rebuildUniqueValues replaces the unique helper rows of a field: it rejects
// duplicate normalized values with the first conflicting record IDs and then
// inserts one row per non-empty value.
func (s *Service) rebuildUniqueValues(ctx context.Context, q db.Querier, field Field) error {
	raw, rawErr := recordsWithFieldActive(ctx, q, field.TableID, field.ID)
	stored, err := db.One("field", raw, rawErr)
	if err != nil {
		return err
	}
	grouped := make(map[string][]string, len(stored))
	for _, value := range stored {
		var decoded any
		if err := json.Unmarshal([]byte(value.Raw), &decoded); err != nil {
			continue
		}
		canonical, ok := CanonicalUniqueValue(s.registry, field, decoded)
		if !ok {
			continue
		}
		grouped[canonical] = append(grouped[canonical], value.RecordID)
	}
	var conflicts []string
	for _, recordIDs := range grouped {
		if len(recordIDs) < 2 {
			continue
		}
		for _, recordID := range recordIDs {
			if len(conflicts) < maxConversionIDs {
				conflicts = append(conflicts, recordID)
			}
		}
		if len(conflicts) >= maxConversionIDs {
			break
		}
	}
	if len(conflicts) > 0 {
		return errDuplicateValue(field.ID, conflicts)
	}
	if err := DeleteUniqueValuesForField(ctx, q, field.TableID, field.ID); err != nil {
		return err
	}
	for canonical, recordIDs := range grouped {
		if _, err := InsertUniqueValue(ctx, q, UniqueValue{
			TenantID: field.TenantID, TableID: field.TableID, FieldID: field.ID,
			RecordID: recordIDs[0], Value: canonical,
		}); err != nil {
			return err
		}
	}
	return nil
}
