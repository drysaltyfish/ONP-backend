package records

import (
	"context"
	"errors"
	"sort"
	"unicode/utf8"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/jackc/pgx/v5"
)

// fieldSet indexes the active fields of a table by ID.
type fieldSet struct {
	list []data.Field
	byID map[string]data.Field
}

func newFieldSet(fields []data.Field) fieldSet {
	byID := make(map[string]data.Field, len(fields))
	for _, field := range fields {
		byID[field.ID] = field
	}
	return fieldSet{list: fields, byID: byID}
}

// IDs lists every active field ID.
func (f fieldSet) IDs() []string {
	out := make([]string, 0, len(f.list))
	for _, field := range f.list {
		out = append(out, field.ID)
	}
	return out
}

// normalizer validates and normalizes submitted cell values against the field
// registry. It is the only place a client value becomes a stored value, so the
// REST write path, the batch path, the dry run and ApplyCell share it.
type normalizer struct {
	registry *fieldtype.Registry
	set      fieldSet
	// writable holds the field IDs the caller may write.
	writable map[string]struct{}
	// textLimit is limit.text_length; zero means "no extra cap".
	textLimit int64
}

// normalizedWrite is the outcome of one normalization pass. The three problem
// buckets are kept apart because they map to different status codes.
type normalizedWrite struct {
	Values      map[string]any
	Diagnostics []map[string]any
	ReadOnly    []string
	Forbidden   []string
}

// normalize validates and canonicalizes the submitted values. An absent member
// leaves a field untouched; an explicit null clears it.
func (n *normalizer) normalize(ctx context.Context, q data.Querier, tenantID string, writes map[string]any) (normalizedWrite, error) {
	out := normalizedWrite{Values: make(map[string]any, len(writes))}
	keys := make([]string, 0, len(writes))
	for key := range writes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	// userValues collects the normalized user IDs per field so the tenant
	// membership check is one query for the whole write.
	userValues := map[string][]string{}
	for _, fieldID := range keys {
		raw := writes[fieldID]
		field, known := n.set.byID[fieldID]
		if !known {
			out.Diagnostics = append(out.Diagnostics, fieldDiagnostic(fieldID, "field does not exist"))
			continue
		}
		if field.System || n.registry.IsServerAssigned(field.Type) {
			out.ReadOnly = append(out.ReadOnly, fieldID)
			continue
		}
		if _, ok := n.writable[fieldID]; !ok {
			out.Forbidden = append(out.Forbidden, fieldID)
			continue
		}
		normalized, err := n.registry.NormalizeValue(field.Type, field.ValueContext(), raw)
		if err != nil {
			var valueErr *fieldtype.ValueError
			if errors.As(err, &valueErr) {
				out.Diagnostics = append(out.Diagnostics, fieldDiagnostic(fieldID, valueErr.Reason))
				continue
			}
			return out, errs.Internal(err)
		}
		if normalized != nil && n.textLimit > 0 {
			if text, ok := normalized.(string); ok && n.registry.Kind(field.Type) == fieldtype.KindText {
				if int64(utf8.RuneCountInString(text)) > n.textLimit {
					out.Diagnostics = append(out.Diagnostics, fieldDiagnostic(fieldID,
						"must be at most "+itoa64(n.textLimit)+" characters"))
					continue
				}
			}
		}
		out.Values[fieldID] = normalized
		if normalized != nil && field.Type == fieldtype.User {
			ids, err := userIDsOf(normalized)
			if err != nil {
				return out, errs.Internal(err)
			}
			userValues[fieldID] = ids
		}
	}
	if len(userValues) > 0 {
		if err := n.checkUsers(ctx, q, tenantID, userValues, &out); err != nil {
			return out, err
		}
	}
	return out, nil
}

// checkUsers rejects user IDs that are not members of the caller's tenant.
func (n *normalizer) checkUsers(ctx context.Context, q data.Querier, tenantID string, userValues map[string][]string, out *normalizedWrite) error {
	all := make([]string, 0, len(userValues))
	for _, ids := range userValues {
		all = append(all, ids...)
	}
	missing, err := missingTenantUsers(ctx, q, tenantID, all)
	if err != nil {
		return errs.Internal(err)
	}
	if len(missing) == 0 {
		return nil
	}
	missingSet := make(map[string]struct{}, len(missing))
	for _, id := range missing {
		missingSet[id] = struct{}{}
	}
	fields := make([]string, 0, len(userValues))
	for fieldID := range userValues {
		fields = append(fields, fieldID)
	}
	sort.Strings(fields)
	for _, fieldID := range fields {
		for _, id := range userValues[fieldID] {
			if _, bad := missingSet[id]; bad {
				out.Diagnostics = append(out.Diagnostics, fieldDiagnostic(fieldID, "user does not belong to the tenant: "+id))
				delete(out.Values, fieldID)
				break
			}
		}
	}
	return nil
}

// checkRequired rejects a missing or cleared required field. creating checks
// every required field; otherwise only the submitted ones are inspected.
func checkRequired(set fieldSet, values map[string]any, creating bool) []map[string]any {
	var diags []map[string]any
	for _, field := range set.list {
		if !field.Required || field.System || field.Type == fieldtype.AutoNumber {
			continue
		}
		value, submitted := values[field.ID]
		if !submitted {
			if creating {
				diags = append(diags, fieldDiagnostic(field.ID, "field is required"))
			}
			continue
		}
		if isEmptyValue(value) {
			diags = append(diags, fieldDiagnostic(field.ID, "field is required"))
		}
	}
	return diags
}

// userIDsOf extracts the normalized user IDs of a user cell.
func userIDsOf(value any) ([]string, error) {
	switch typed := value.(type) {
	case string:
		if typed == "" {
			return nil, nil
		}
		return []string{typed}, nil
	case []string:
		return typed, nil
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, errors.New("records: normalized user value is not a string")
			}
			out = append(out, text)
		}
		return out, nil
	case nil:
		return nil, nil
	default:
		return nil, errors.New("records: normalized user value has an unsupported shape")
	}
}

// itoa64 renders an int64 without importing strconv in this file.
func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	negative := n < 0
	if negative {
		n = -n
	}
	var digits [20]byte
	pos := len(digits)
	for n > 0 {
		pos--
		digits[pos] = byte('0' + n%10)
		n /= 10
	}
	if negative {
		pos--
		digits[pos] = '-'
	}
	return string(digits[pos:])
}

var _ = pgx.ErrNoRows
