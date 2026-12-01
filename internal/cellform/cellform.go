// Package cellform owns one fact: the shape of a cell on the wire.
//
// A cell has two forms. The stored form is what the write path persists and what
// every reader derives from: a target record id, a canonical decimal, a date
// text, a neutralised text. The wire form is what one file format or one JSON
// body carries it as: the CSV cell text, the JSON value, the native cell of a
// workbook.
//
// Before this package the three encoders and the two parsers each answered that
// question on their own and disagreed: a multi-value relation left the service
// as Go struct text in CSV and xlsx and as an object array the specification
// forbids in JSON, and the formula neutralisation of the export was never undone
// by the import. Both were silent. The rule of this package is therefore that
// every conversion the files need is stated once, and that the round trip
// FromWire(ToWire(x)) == x holds (in the range the format can express), which is
// what makes "the exported file can be imported back" an assertable property.
package cellform

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
)

// Format is one wire format. The three formats disagree about exactly the facts
// this file enumerates: text versus native cell, comma separated list versus
// array, neutralised versus raw text.
type Format int

const (
	// FormatCSV is one cell of the header row's columns, as text.
	FormatCSV Format = iota
	// FormatJSON is one member of the exported JSON object.
	FormatJSON
	// FormatXLSX is one cell of a worksheet, which may hold a native number or
	// date instead of text.
	FormatXLSX
)

// DateTime is the wire form of a date or date-time cell in a workbook: the
// instant and whether the cell holds a date only. A workbook cell is a number
// with a display format, so both facts travel together and the workbook writer
// picks the style.
type DateTime struct {
	At       time.Time
	DateOnly bool
}

// ToWire renders one stored value as its wire form.
//
// The value may still be the read shape of a relation or lookup cell: the read
// pipeline decorates those into summaries, so the stored form is recovered
// first (link.StoredForm) instead of asking every caller to know both shapes.
// A CSV cell is text by definition, which is why the CSV rendering is total: a
// value the module cannot name still has one text cell, and refusing it would
// cost the whole file instead of one cell. The JSON and workbook renderings do
// refuse it, because a JSON member and a worksheet cell make a claim about the
// value's type.
func ToWire(field data.Field, stored any, format Format) (any, error) {
	value := link.StoredForm(stored)
	switch typed := value.(type) {
	case nil:
		return nil, nil
	case []any:
		return listToWire(field, typed, format)
	case []string:
		items := make([]any, len(typed))
		for index, item := range typed {
			items[index] = item
		}
		return listToWire(field, items, format)
	case bool:
		if format == FormatCSV {
			return strconv.FormatBool(typed), nil
		}
		return typed, nil
	case string:
		return textToWire(field, typed, format), nil
	case time.Time:
		return timeToWire(field, typed, format), nil
	case json.Number:
		return numberToWire(typed.String(), format), nil
	case int:
		return numberToWire(strconv.Itoa(typed), format), nil
	case int64:
		return numberToWire(strconv.FormatInt(typed, 10), format), nil
	case float64:
		return numberToWire(strconv.FormatFloat(typed, 'f', -1, 64), format), nil
	case DateTime:
		return formatDateTime(typed), nil
	default:
		if format == FormatCSV {
			return fmt.Sprint(value), nil
		}
		return nil, fmt.Errorf("cellform: %T is not a cell value", stored)
	}
}

// FromWire turns one wire value back into the stored form. It is the inverse of
// ToWire for every shape a format can express: the neutralising prefix is
// removed, a comma separated list or a JSON array becomes the member list, and a
// native workbook cell becomes the stored text the field validator expects.
//
// The result is the value the write path normalizes, not a validated one: what
// the field accepts is the field type's decision, exactly as a typed API call
// would be validated once.
func FromWire(field data.Field, wire any, format Format) (any, error) {
	switch typed := wire.(type) {
	case nil:
		return nil, nil
	case DateTime:
		return formatDateTime(typed), nil
	case time.Time:
		return formatDateTime(DateTime{At: typed.UTC(), DateOnly: isDateOnlyField(field)}), nil
	case json.Number:
		return canonicalText(typed.String()), nil
	case int:
		return strconv.Itoa(typed), nil
	case int64:
		return strconv.FormatInt(typed, 10), nil
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64), nil
	case bool:
		return typed, nil
	case []any:
		return listFromWire(typed)
	case []string:
		items := make([]any, len(typed))
		for index, item := range typed {
			items[index] = item
		}
		return listFromWire(items)
	case string:
		return textFromWire(field, typed, format)
	default:
		return nil, fmt.Errorf("cellform: %T is not a cell value", wire)
	}
}

// CanonicalNumber rewrites one number as the canonical decimal the field
// validator accepts. A workbook may state a large number in exponent form; the
// rest is already canonical and is returned unchanged so its digits are never
// put through a float.
func CanonicalNumber(text string) (string, bool) {
	if _, err := strconv.ParseFloat(text, 64); err != nil {
		return "", false
	}
	return canonicalText(text), true
}

// canonicalText is CanonicalNumber for a text that is already known to be a
// number.
func canonicalText(text string) string {
	if !strings.ContainsAny(text, "eE") {
		return text
	}
	parsed, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return text
	}
	return strconv.FormatFloat(parsed, 'f', -1, 64)
}

// textToWire renders one stored text as the wire form of its field.
func textToWire(field data.Field, text string, format Format) any {
	if format == FormatXLSX && text == "" {
		return nil
	}
	switch {
	case isNumberField(field.Type):
		// A number is a native cell in a workbook and the canonical decimal
		// everywhere else; a value the sheet cannot hold as a number stays text
		// instead of being rounded away.
		if format == FormatXLSX {
			return numericValue(text)
		}
		return text
	case isDateField(field.Type):
		if format == FormatXLSX {
			if at, ok := parseDate(text); ok {
				return DateTime{At: at.At, DateOnly: at.DateOnly && !isDateTimeField(field)}
			}
		}
		return text
	}
	if format == FormatCSV {
		return neutralise(text)
	}
	return text
}

// timeToWire renders one typed instant: a native date cell in a workbook and the
// stored text everywhere else.
func timeToWire(field data.Field, at time.Time, format Format) any {
	dateOnly := isDateOnlyField(field)
	if format == FormatXLSX {
		return DateTime{At: at.UTC(), DateOnly: dateOnly}
	}
	return formatDateTime(DateTime{At: at.UTC(), DateOnly: dateOnly})
}

// numberToWire renders one number another reader already typed.
func numberToWire(text string, format Format) any {
	if format == FormatXLSX {
		return numericValue(text)
	}
	return text
}

// listToWire renders one multi-value cell: an array in JSON, the members joined
// by commas everywhere else. The CSV writer quotes the cell, which is what makes
// it a single cell of one field rather than several columns.
func listToWire(field data.Field, items []any, format Format) (any, error) {
	if format == FormatJSON {
		out := make([]any, len(items))
		for index, item := range items {
			wire, err := ToWire(field, item, format)
			if err != nil {
				return nil, err
			}
			out[index] = wire
		}
		return out, nil
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		wire, err := ToWire(field, item, format)
		if err != nil {
			return nil, err
		}
		text, ok := wire.(string)
		if !ok {
			return nil, fmt.Errorf("cellform: list member %T is not a cell", item)
		}
		if text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, listSeparator), nil
}

// listFromWire turns the members of one multi-value cell back into the member
// list the write path normalizes.
func listFromWire(items []any) (any, error) {
	out := make([]any, len(items))
	for index, item := range items {
		switch typed := item.(type) {
		case string:
			out[index] = typed
		case json.Number:
			out[index] = typed.String()
		case nil:
			continue
		default:
			return nil, fmt.Errorf("cellform: %T is not a cell value", item)
		}
	}
	return out, nil
}

// textFromWire turns one text cell back into the stored form of its field. A
// multi-value field accepts both shapes a file can carry: the JSON array literal
// the API documents and the comma separated cell the CSV export writes.
func textFromWire(field data.Field, text string, format Format) (any, error) {
	if text == "" {
		return nil, nil
	}
	switch {
	case isMultiField(field.Type):
		return listFromText(text)
	case field.Type == fieldtype.Lookup:
		// A lookup cell stores nothing: its value is derived from the relation,
		// so its wire form is the looked-up value itself. A text cell carrying
		// the list separator is the multi-value case, which is the one ambiguity
		// a text format cannot resolve: a looked-up value that contains a comma
		// reads back as two values.
		if !strings.Contains(text, listSeparator) {
			return text, nil
		}
		return listFromText(text)
	case isBoolField(field.Type):
		// strconv.ParseBool covers what a spreadsheet stores for a checkbox both
		// raw (1/0) and formatted (true/false).
		value, err := strconv.ParseBool(strings.TrimSpace(text))
		if err != nil {
			return nil, errors.New("must be true or false")
		}
		return value, nil
	case isNumberField(field.Type), isDateField(field.Type):
		// A text cell is handed to the field validator as it is stated: the
		// field decides what a number or a date is.
		return text, nil
	}
	if format == FormatCSV {
		return denetralise(text), nil
	}
	return text, nil
}

// listFromText splits one multi-value cell. A JSON array literal is the shape
// the API documents and the JSON export writes; the comma separated form is the
// shape the CSV export writes, so accepting both is what makes the two halves
// agree.
func listFromText(text string) (any, error) {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "[") {
		var list []any
		if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
			return nil, errors.New("must be a JSON array of ids")
		}
		return listFromWire(list)
	}
	parts := strings.Split(text, listSeparator)
	out := make([]any, 0, len(parts))
	for _, part := range parts {
		if item := strings.TrimSpace(part); item != "" {
			out = append(out, item)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// listSeparator is the character that separates the members of one multi-value
// cell in a text format. The CSV writer quotes the cell because of it.
const listSeparator = ","

// neutralise prefixes a text cell a spreadsheet would evaluate as a formula.
// The apostrophe itself is escaped, so the prefix stays invertible: a stored
// value that begins with one is written with two.
func neutralise(text string) string {
	if text == "" || !isFormulaLead(text[0]) {
		return text
	}
	return "'" + text
}

// denetralise removes the prefix neutralise added, and only that one: a text
// that begins with an apostrophe the file's author wrote is kept when the next
// character is not one of the formula leads.
func denetralise(text string) string {
	if len(text) > 1 && text[0] == '\'' && isFormulaLead(text[1]) {
		return text[1:]
	}
	return text
}

// isFormulaLead reports whether a spreadsheet reads a cell starting with this
// character as a formula. The apostrophe is included because the export escapes
// it, which is what keeps neutralise and denetralise inverse.
func isFormulaLead(first byte) bool {
	switch first {
	case '\'', '=', '+', '-', '@':
		return true
	default:
		return false
	}
}

// numericValue renders a canonical decimal as a numeric cell. An integer is an
// int64 so its digits reach the cell untouched; anything else is a float64,
// which is the precision a spreadsheet holds anyway.
func numericValue(text string) any {
	if !strings.ContainsAny(text, ".eE") {
		if parsed, err := strconv.ParseInt(text, 10, 64); err == nil {
			return parsed
		}
	}
	if parsed, err := strconv.ParseFloat(text, 64); err == nil {
		return parsed
	}
	return text
}

// parseDate reads a stored date or a date-time. The second fact is whether the
// value is date only, which is what selects a workbook's display format.
func parseDate(text string) (DateTime, bool) {
	for _, layout := range []string{fieldtype.TimestampLayout, fieldtype.DateLayout, time.RFC3339, "2006-01-02 15:04:05"} {
		if at, err := time.Parse(layout, text); err == nil {
			return DateTime{At: at.UTC(), DateOnly: layout == fieldtype.DateLayout}, true
		}
	}
	return DateTime{}, false
}

// formatDateTime renders a date wire value as the stored text of its field.
func formatDateTime(value DateTime) string {
	if value.DateOnly {
		return value.At.UTC().Format(fieldtype.DateLayout)
	}
	return value.At.UTC().Format(fieldtype.TimestampLayout)
}

// isDateOnlyField reports whether a field stores a date without a time.
func isDateOnlyField(field data.Field) bool {
	return field.Type == fieldtype.Date && !isDateTimeField(field)
}

// isDateTimeField reports whether a date field stores a date-time rather than a
// date-only value.
func isDateTimeField(field data.Field) bool {
	format, _ := field.Property["format"].(string)
	return format == "datetime"
}

// The four classifications below are the only place that answers "which wire
// shape does this field type have". They are stated here instead of asked from
// the field type registry so that the cell module depends on nothing but the
// field definition: the registry owns validation and indexing, not the shape of
// a file. Adding a field type is a change to this file and to no encoder.
//
// isNumberField reports whether the field stores a number.
func isNumberField(fieldType fieldtype.Type) bool {
	return fieldType == fieldtype.Number || fieldType == fieldtype.AutoNumber
}

// IsDateField reports whether the field type stores a date or an instant. A
// workbook states either as a serial number, so the reader has to know which
// numeric cells are dates before the value reaches the module.
func IsDateField(fieldType fieldtype.Type) bool { return isDateField(fieldType) }

// isDateField reports whether the field stores a date or an instant.
func isDateField(fieldType fieldtype.Type) bool {
	switch fieldType {
	case fieldtype.Date, fieldtype.CreatedTime, fieldtype.UpdatedTime:
		return true
	default:
		return false
	}
}

// isBoolField reports whether the field stores a checkbox.
func isBoolField(fieldType fieldtype.Type) bool {
	return fieldType == fieldtype.Checkbox
}

// isMultiField reports whether the field stores a list of ids rather than one
// value.
func isMultiField(fieldType fieldtype.Type) bool {
	switch fieldType {
	case fieldtype.MultiSelect, fieldtype.User, fieldtype.DuplexLink:
		return true
	default:
		return false
	}
}
