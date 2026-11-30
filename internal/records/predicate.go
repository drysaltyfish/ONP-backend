package records

import (
	"math/big"
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// matchesPredicate evaluates a stored row predicate against one record's data.
// It is the write-side counterpart of the query compiler ticket 08 owns: the
// write path only needs "does this row fall inside the writable scope", so it
// interprets the filter DSL in process. A predicate that cannot be evaluated
// (unknown field, unknown operator, malformed value) never matches, which
// denies the write instead of silently widening the scope.
// MatchesPredicate evaluates a stored row predicate against one record's data.
// It is the in-process interpreter the write path uses; ticket 11 reuses it to
// decide whether a link target row falls inside the caller's read scope, so the
// read and write paths never disagree about a predicate.
func MatchesPredicate(registry *fieldtype.Registry, fields []data.Field, cellData map[string]any, predicate map[string]any) bool {
	byID := make(map[string]data.Field, len(fields))
	for _, field := range fields {
		byID[field.ID] = field
	}
	return matchesPredicate(registry, byID, cellData, predicate)
}

func matchesPredicate(registry *fieldtype.Registry, fields map[string]data.Field, cellData map[string]any, predicate map[string]any) bool {
	if len(predicate) == 0 {
		return true
	}
	return matchNode(registry, fields, cellData, predicate)
}

func matchNode(registry *fieldtype.Registry, fields map[string]data.Field, cellData map[string]any, node map[string]any) bool {
	if len(node) == 0 {
		return true
	}
	if children, ok := node["and"]; ok {
		list, ok := children.([]any)
		if !ok {
			return false
		}
		for _, child := range list {
			childNode, ok := child.(map[string]any)
			if !ok || !matchNode(registry, fields, cellData, childNode) {
				return false
			}
		}
		return true
	}
	if children, ok := node["or"]; ok {
		list, ok := children.([]any)
		if !ok {
			return false
		}
		for _, child := range list {
			childNode, ok := child.(map[string]any)
			if ok && matchNode(registry, fields, cellData, childNode) {
				return true
			}
		}
		return false
	}
	if child, ok := node["not"]; ok {
		childNode, ok := child.(map[string]any)
		if !ok {
			return false
		}
		return !matchNode(registry, fields, cellData, childNode)
	}
	return matchLeaf(registry, fields, cellData, node)
}

func matchLeaf(registry *fieldtype.Registry, fields map[string]data.Field, cellData map[string]any, node map[string]any) bool {
	fieldID, _ := node["field"].(string)
	op, _ := node["op"].(string)
	field, known := fields[fieldID]
	if !known || op == "" {
		return false
	}
	current := cellData[fieldID]
	target := node["value"]
	switch op {
	case fieldtype.OpIsEmpty:
		return isEmptyValue(current)
	case fieldtype.OpIsNotEmpty:
		return !isEmptyValue(current)
	}
	if isEmptyValue(current) {
		// Comparison operators never match a missing value; that keeps an empty
		// cell out of every scoped row instead of matching by accident.
		return false
	}
	switch op {
	case fieldtype.OpEq:
		return compareValues(registry, field, current, target) == 0
	case fieldtype.OpNeq:
		return compareValues(registry, field, current, target) != 0
	case fieldtype.OpGt:
		return compareValues(registry, field, current, target) > 0
	case fieldtype.OpGte:
		return compareValues(registry, field, current, target) >= 0
	case fieldtype.OpLt:
		return compareValues(registry, field, current, target) < 0
	case fieldtype.OpLte:
		return compareValues(registry, field, current, target) <= 0
	case fieldtype.OpBetween:
		bounds, ok := toSlice(target)
		if !ok || len(bounds) != 2 {
			return false
		}
		return compareValues(registry, field, current, bounds[0]) >= 0 &&
			compareValues(registry, field, current, bounds[1]) <= 0
	case fieldtype.OpContains:
		return strings.Contains(textOf(current), textOf(target))
	case fieldtype.OpStartsWith:
		return strings.HasPrefix(textOf(current), textOf(target))
	case fieldtype.OpEndsWith:
		return strings.HasSuffix(textOf(current), textOf(target))
	case fieldtype.OpHasMember:
		return sliceContains(current, target)
	case fieldtype.OpHasAny:
		wanted, ok := toSlice(target)
		if !ok {
			return sliceContains(current, target)
		}
		for _, candidate := range wanted {
			if sliceContains(current, candidate) {
				return true
			}
		}
		return false
	case fieldtype.OpHasAll:
		wanted, ok := toSlice(target)
		if !ok {
			return sliceContains(current, target)
		}
		for _, candidate := range wanted {
			if !sliceContains(current, candidate) {
				return false
			}
		}
		return len(wanted) > 0
	default:
		return false
	}
}

// compareValues orders a stored value against a predicate value. Both sides are
// normalized through the field type so a number stored as "1.50" matches the
// predicate value 1.5 and a date stored as UTC text compares lexicographically.
func compareValues(registry *fieldtype.Registry, field data.Field, current, target any) int {
	normalizedCurrent := normalizeForCompare(registry, field, current)
	normalizedTarget := normalizeForCompare(registry, field, target)
	if registry != nil && registry.Kind(field.Type) == fieldtype.KindDecimal {
		left, okLeft := new(big.Rat).SetString(textOf(normalizedCurrent))
		right, okRight := new(big.Rat).SetString(textOf(normalizedTarget))
		if okLeft && okRight {
			return left.Cmp(right)
		}
	}
	left, right := textOf(normalizedCurrent), textOf(normalizedTarget)
	switch {
	case left < right:
		return -1
	case left > right:
		return 1
	default:
		return 0
	}
}

func normalizeForCompare(registry *fieldtype.Registry, field data.Field, raw any) any {
	if registry == nil || raw == nil {
		return raw
	}
	normalized, err := registry.NormalizeValue(field.Type, field.ValueContext(), raw)
	if err != nil || normalized == nil {
		return raw
	}
	return normalized
}

// isEmptyValue reports whether a cell holds no value. An empty string and an
// empty array are empty; a false checkbox and the number zero are values.
func isEmptyValue(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case string:
		return typed == ""
	case []any:
		return len(typed) == 0
	case []string:
		return len(typed) == 0
	default:
		return false
	}
}

// textOf renders a scalar as its comparison text.
func textOf(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case int64:
		return big.NewInt(typed).String()
	case int:
		return big.NewInt(int64(typed)).String()
	case float64:
		return big.NewRat(int64(typed*1e6), 1e6).FloatString(6)
	case []any:
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			parts = append(parts, textOf(item))
		}
		return strings.Join(parts, ",")
	case []string:
		return strings.Join(typed, ",")
	default:
		return ""
	}
}

func toSlice(value any) ([]any, bool) {
	switch typed := value.(type) {
	case []any:
		return typed, true
	case []string:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			out = append(out, item)
		}
		return out, true
	default:
		return nil, false
	}
}

// sliceContains reports whether a multi-value cell contains the candidate. A
// single-value cell (a non-multiple user field) compares directly.
func sliceContains(current, candidate any) bool {
	items, ok := toSlice(current)
	if !ok {
		return textOf(current) == textOf(candidate) && textOf(candidate) != ""
	}
	want := textOf(candidate)
	for _, item := range items {
		if textOf(item) == want {
			return true
		}
	}
	return false
}
