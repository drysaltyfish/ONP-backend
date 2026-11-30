package query_test

// This file is the Go reference implementation of the filter DSL the semantics
// tests compare the compiled SQL against. It is written from the specification
// (spec.md §6, ticket 08) over normalized cell values, independently of the
// compiler: matching one filter both in Go and in PostgreSQL is what makes the
// comparison meaningful.

import (
	"strconv"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

type refField struct {
	id       string
	typ      fieldtype.Type
	options  []fieldtype.Option
	multiple bool
	dateTime bool
}

func newRefField(field data.Field) refField {
	multiple, _ := field.Property["multiple"].(bool)
	format, _ := field.Property["format"].(string)
	dateTime := format == "datetime" || field.Type == fieldtype.CreatedTime || field.Type == fieldtype.UpdatedTime
	return refField{id: field.ID, typ: field.Type, options: field.Options, multiple: multiple, dateTime: dateTime}
}

type refRow struct {
	id   string
	data map[string]any
}

// refMatches evaluates one filter node over one normalized record.
func refMatches(fields map[string]refField, row refRow, node map[string]any) bool {
	if children, ok := node["and"].([]any); ok {
		for _, child := range children {
			childNode, _ := child.(map[string]any)
			if !refMatches(fields, row, childNode) {
				return false
			}
		}
		return true
	}
	if children, ok := node["or"].([]any); ok {
		for _, child := range children {
			childNode, _ := child.(map[string]any)
			if refMatches(fields, row, childNode) {
				return true
			}
		}
		return false
	}
	if child, ok := node["not"].(map[string]any); ok {
		return !refMatches(fields, row, child)
	}
	fieldID, _ := node["field"].(string)
	field, known := fields[fieldID]
	if !known {
		return false
	}
	op, _ := node["op"].(string)
	return refLeafMatches(field, row.data[fieldID], op, node["value"])
}

func refLeafMatches(field refField, current any, op string, value any) bool {
	switch op {
	case "is_empty":
		return refEmpty(current)
	case "is_not_empty":
		return !refEmpty(current)
	}
	if current == nil {
		// A comparison never matches a missing or null cell; that is the SQL
		// null semantics the compiled fragment relies on.
		return false
	}
	switch field.typ {
	case fieldtype.Text, fieldtype.Phone, fieldtype.URL, fieldtype.SingleSelect:
		return refTextMatches(field, current, op, value)
	case fieldtype.Number, fieldtype.AutoNumber:
		return refNumberMatches(current, op, value)
	case fieldtype.Date, fieldtype.CreatedTime, fieldtype.UpdatedTime:
		return refDateMatches(field, current, op, value)
	case fieldtype.Checkbox:
		want, ok := value.(bool)
		if !ok {
			return false
		}
		got, ok := current.(bool)
		if !ok {
			return false
		}
		switch op {
		case "eq":
			return got == want
		case "neq":
			return got != want
		}
		return false
	case fieldtype.MultiSelect:
		return refMembershipMatch(field, current, op, value)
	case fieldtype.User, fieldtype.CreatedBy, fieldtype.UpdatedBy:
		return refUserMatch(field, current, op, value)
	}
	return false
}

func refEmpty(value any) bool {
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

func refTextMatches(field refField, current any, op string, value any) bool {
	stored, ok := current.(string)
	if !ok {
		return false
	}
	wanted, ok := value.(string)
	if !ok {
		return false
	}
	if field.typ == fieldtype.SingleSelect {
		resolved, found := refOptionID(field.options, wanted)
		if !found {
			return false
		}
		wanted = resolved
	}
	switch op {
	case "eq":
		return stored == wanted
	case "neq":
		return stored != wanted
	case "contains":
		return strings.Contains(strings.ToLower(stored), strings.ToLower(wanted))
	case "starts_with":
		return strings.HasPrefix(strings.ToLower(stored), strings.ToLower(wanted))
	case "ends_with":
		return strings.HasSuffix(strings.ToLower(stored), strings.ToLower(wanted))
	}
	return false
}

func refNumberMatches(current any, op string, value any) bool {
	left, ok := refDecimal(current)
	if !ok {
		return false
	}
	if op == "between" {
		bounds, ok := value.([]any)
		if !ok || len(bounds) != 2 {
			return false
		}
		low, okLow := refDecimal(bounds[0])
		high, okHigh := refDecimal(bounds[1])
		if !okLow || !okHigh {
			return false
		}
		return fieldtype.CompareDecimals(left, low) >= 0 && fieldtype.CompareDecimals(left, high) <= 0
	}
	right, ok := refDecimal(value)
	if !ok {
		return false
	}
	comparison := fieldtype.CompareDecimals(left, right)
	switch op {
	case "eq":
		return comparison == 0
	case "neq":
		return comparison != 0
	case "gt":
		return comparison > 0
	case "gte":
		return comparison >= 0
	case "lt":
		return comparison < 0
	case "lte":
		return comparison <= 0
	}
	return false
}

func refDateMatches(field refField, current any, op string, value any) bool {
	stored, ok := current.(string)
	if !ok {
		return false
	}
	if op == "between" {
		bounds, ok := value.([]any)
		if !ok || len(bounds) != 2 {
			return false
		}
		low, okLow := refDateValue(field, bounds[0], false)
		high, okHigh := refDateValue(field, bounds[1], true)
		if !okLow || !okHigh {
			return false
		}
		return stored >= low && stored <= high
	}
	wanted, ok := refDateValue(field, value, false)
	if !ok {
		return false
	}
	switch op {
	case "eq":
		return stored == wanted
	case "neq":
		return stored != wanted
	case "gt":
		return stored > wanted
	case "gte":
		return stored >= wanted
	case "lt":
		return stored < wanted
	case "lte":
		return stored <= wanted
	}
	return false
}

func refDateValue(field refField, value any, upper bool) (string, bool) {
	text, ok := value.(string)
	if !ok {
		return "", false
	}
	if field.dateTime {
		if len(text) == len(fieldtype.DateLayout) {
			if _, err := time.Parse(fieldtype.DateLayout, text); err == nil {
				if upper {
					return text + "T23:59:59Z", true
				}
				return text + "T00:00:00Z", true
			}
		}
		parsed, err := time.Parse(time.RFC3339, text)
		if err != nil {
			return "", false
		}
		return parsed.UTC().Format(fieldtype.TimestampLayout), true
	}
	if parsed, err := time.Parse(fieldtype.DateLayout, text); err == nil {
		return parsed.Format(fieldtype.DateLayout), true
	}
	if parsed, err := time.Parse(time.RFC3339, text); err == nil {
		return parsed.UTC().Format(fieldtype.DateLayout), true
	}
	return "", false
}

func refMembershipMatch(field refField, current any, op string, value any) bool {
	if op != "has_member" && op != "has_any" && op != "has_all" {
		return false
	}
	wanted, ok := refStringList(field, value)
	if !ok {
		return false
	}
	stored := refStoredMembers(field, current)
	contains := func(id string) bool {
		for _, item := range stored {
			if item == id {
				return true
			}
		}
		return false
	}
	if op == "has_all" {
		if len(wanted) == 0 {
			return false
		}
		for _, id := range wanted {
			if !contains(id) {
				return false
			}
		}
		return true
	}
	for _, id := range wanted {
		if contains(id) {
			return true
		}
	}
	return false
}

func refUserMatch(field refField, current any, op string, value any) bool {
	if op == "has_member" || op == "has_any" {
		return refMembershipMatch(field, current, "has_any", value)
	}
	stored, ok := current.(string)
	if !ok {
		return false
	}
	wanted, ok := value.(string)
	if !ok {
		return false
	}
	switch op {
	case "eq":
		return stored == wanted
	case "neq":
		return stored != wanted
	}
	return false
}

func refStoredMembers(field refField, current any) []string {
	switch typed := current.(type) {
	case string:
		return []string{typed}
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	case []string:
		return typed
	}
	return nil
}

func refStringList(field refField, value any) ([]string, bool) {
	var raw []any
	switch typed := value.(type) {
	case []any:
		raw = typed
	case string:
		raw = []any{typed}
	default:
		return nil, false
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		text, ok := item.(string)
		if !ok {
			return nil, false
		}
		if field.typ == fieldtype.MultiSelect {
			resolved, found := refOptionID(field.options, text)
			if !found {
				return nil, false
			}
			text = resolved
		}
		out = append(out, text)
	}
	return out, true
}

func refOptionID(options []fieldtype.Option, value string) (string, bool) {
	for _, option := range options {
		if option.ID == value {
			return option.ID, true
		}
	}
	for _, option := range options {
		if strings.EqualFold(option.Name, value) {
			return option.ID, true
		}
	}
	return "", false
}

func refDecimal(value any) (string, bool) {
	text := ""
	switch typed := value.(type) {
	case string:
		text = typed
	case float64:
		text = strconv.FormatFloat(typed, 'f', -1, 64)
	case int:
		text = strconv.Itoa(typed)
	case int64:
		text = strconv.FormatInt(typed, 10)
	default:
		return "", false
	}
	return fieldtype.CanonicalDecimal(text)
}
