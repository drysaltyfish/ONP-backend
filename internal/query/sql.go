package query

import (
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// quoteField renders one field ID as a quoted JSON path literal. Field IDs are
// validated ULIDs taken from the stored field definitions before they reach
// this function, and quoting keeps the statement safe by construction: values
// are always parameters, never literals.
func quoteField(fieldID string) string {
	return "'" + strings.ReplaceAll(fieldID, "'", "''") + "'"
}

// emptySQL renders the is_empty predicate of one field. A missing key, a JSON
// null, an empty string and an empty array are empty; a false checkbox and the
// number zero are values.
func emptySQL(quoted string) string {
	path := "data->" + quoted
	text := "data->>" + quoted
	return "((NOT (data ? " + quoted + "))" +
		" OR (" + path + ") = 'null'::jsonb" +
		" OR (jsonb_typeof(" + path + ") = 'string' AND (" + text + ") = '')" +
		" OR (jsonb_typeof(" + path + ") = 'array' AND jsonb_array_length(" + path + ") = 0))"
}

// fieldTypeIsDateTime reports whether a date field stores a date-time.
func fieldTypeIsDateTime(field data.Field) bool {
	if field.Type == fieldtype.CreatedTime || field.Type == fieldtype.UpdatedTime {
		return true
	}
	format, _ := field.Property["format"].(string)
	return format == "datetime"
}

// timeParseDate validates a date-only value.
func timeParseDate(value string) (time.Time, error) {
	return time.Parse(fieldtype.DateLayout, value)
}
