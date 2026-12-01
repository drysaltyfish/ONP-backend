package data

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// Conversion defaults mirror the limit.convert_rows / limit.convert_batch
// registry declarations, so a Service composed without a configuration service
// still bounds one schema change instead of loading the table (ticket 14).
const (
	defaultConvertRows  = 100_000
	defaultConvertBatch = 1_000
)

// conversionResult is the outcome of converting the stored values of a field
// to a new definition. The values themselves are already back in the records:
// the conversion streams them through keyset batches (ticket 14).
type conversionResult struct {
	// Options is the target option list, extended by the options the
	// conversion created for a text-to-select change.
	Options []fieldtype.Option
	// Conflicts lists the first record IDs whose value cannot be converted.
	Conflicts []string
}

// convertRowsLimit is the effective limit.convert_rows of the tenant.
func (s *Service) convertRowsLimit(tenantID string) int64 {
	value := s.limit(tenantID, configsvc.KeyConvertRows)
	if value <= 0 {
		return defaultConvertRows
	}
	return value
}

// convertBatchSize is the effective limit.convert_batch of the tenant.
func (s *Service) convertBatchSize(tenantID string) int {
	value := int(s.limit(tenantID, configsvc.KeyConvertBatch))
	if value <= 0 {
		return defaultConvertBatch
	}
	return value
}

// errConvertRowsLimit reports a field with more stored values than one
// synchronous conversion may rewrite. The request is refused before the first
// batch, and the details name the asynchronous path for larger fields.
func errConvertRowsLimit(current, limit int64) *errs.Error {
	e := errs.New("limit.convert_rows_exceeded", http.StatusUnprocessableEntity,
		"the field has more stored values than one synchronous conversion may rewrite; use an async job to convert it")
	e.Details = map[string]any{
		"resource": "limit.convert_rows", "current": current, "limit": limit,
		"hint": "use an async job to convert a field above limit.convert_rows",
	}
	return e
}

// convertFieldValues rewrites every stored value of a field to the target
// definition. It streams the values through keyset batches, so the heap is
// bounded by limit.convert_batch instead of the table, and writes each page
// back through the caller's transaction: a conflict, a typed error or a later
// failure rolls every page back to the original type and values (ticket 14).
// The caller reports the conflicts and persists the target definition.
func (s *Service) convertFieldValues(ctx context.Context, q db.Querier, current, target Field) (conversionResult, error) {
	total, err := countFieldValues(ctx, q, current.TableID, current.ID)
	if err != nil {
		return conversionResult{}, err
	}
	if target.Type != current.Type {
		// A type change is the client-reachable whole-table load of the past:
		// refuse it before the first batch instead of rewriting half a field.
		if limit := s.convertRowsLimit(current.TenantID); total > limit {
			return conversionResult{}, errConvertRowsLimit(total, limit)
		}
	}
	// UpdateField already holds the table row lock, which keeps writers out.
	// The transaction-scoped advisory lock additionally serializes two
	// conversions of the same table and is released with the transaction
	// (ticket 14).
	if _, err := q.Exec(ctx,
		"SELECT pg_advisory_xact_lock(hashtext('data.field.conversion'), hashtext($1))", current.TableID); err != nil {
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
	batchSize := s.convertBatchSize(current.TenantID)
	after := ""
	converted := 0
	for {
		// One keyset page: read, convert and write it back before the next
		// page is requested. The heap is bounded by batchSize, not by the
		// table, and a failing page leaves the whole transaction to roll back
		// (ticket 14).
		stored, err := recordValuesBatch(ctx, q, current.TableID, current.ID, after, batchSize)
		if err != nil {
			return conversionResult{}, err
		}
		if len(stored) == 0 {
			break
		}
		ids := make([]string, 0, len(stored))
		values := make([]string, 0, len(stored))
		for _, value := range stored {
			var decoded any
			if err := json.Unmarshal([]byte(value.Raw), &decoded); err != nil {
				addConflict(&result, value.RecordID)
				continue
			}
			convertedValue, err := s.registry.ConvertValue(current.Type, decoded, target.Type, convertCtx)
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
				fieldtype.ValueContext{Property: target.Property, Options: options}, convertedValue)
			if err != nil {
				addConflict(&result, value.RecordID)
				continue
			}
			encoded, err := json.Marshal(normalized)
			if err != nil {
				return conversionResult{}, errs.Internal(err)
			}
			ids = append(ids, value.RecordID)
			values = append(values, string(encoded))
		}
		// Conflicts make the caller fail the request, which rolls every page
		// written so far back with the transaction; a conflict page itself is
		// left untouched.
		if len(ids) > 0 {
			if err := rewriteRecordValuesBatch(ctx, q, current.ID, ids, values); err != nil {
				return conversionResult{}, err
			}
			converted += len(ids)
		}
		after = stored[len(stored)-1].RecordID
		s.log.Info("field conversion batch", "tenant_id", current.TenantID,
			"table_id", current.TableID, "field_id", current.ID, "converted", converted, "total", total)
	}
	result.Options = options
	return result, nil
}

func addConflict(result *conversionResult, recordID string) {
	if len(result.Conflicts) < maxConversionIDs {
		result.Conflicts = append(result.Conflicts, recordID)
	}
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
