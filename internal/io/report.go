package io

import (
	"bytes"
	"encoding/csv"
	stdio "io"
	"strconv"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// reportEntry is one rejected row of a dry run, as the report writes it.
type reportEntry struct {
	// Row is the one-based ordinal of the data row; the header is row zero.
	Row int
	// Column is the header of the offending column, or empty when the rejection
	// is about the row as a whole (a row predicate, a missing required field
	// without a column).
	Column string
	// Code is the API error code the real write would have returned.
	Code string
	// Reason is the human-readable explanation.
	Reason string
}

// warningCodePrefix marks a report line that explains a decision instead of
// rejecting a row. A warning does not count as an error: the file imports.
const warningCodePrefix = "warning."

// report collects the rejected rows and the warnings of one dry run.
type report struct {
	entries  []reportEntry
	warnings []reportEntry
}

// add appends one rejected cell or row.
func (r *report) add(row int, column, code, reason string) {
	r.entries = append(r.entries, reportEntry{Row: row, Column: column, Code: code, Reason: reason})
}

// warn appends one decision the dry run took about the file as a whole. The
// warning code carries the warning. prefix, so a client can tell the two kinds
// of line apart without a second column.
func (r *report) warn(row int, column, code, reason string) {
	r.warnings = append(r.warnings, reportEntry{
		Row: row, Column: column, Code: warningCodePrefix + code, Reason: reason,
	})
}

// reader renders the report as CSV. The header is fixed so a client can parse
// the artifact without knowing the import; the encoding is plain UTF-8 (an
// export may add a BOM, a machine-read report does not).
func (r *report) reader() stdio.Reader {
	var buffer bytes.Buffer
	writer := csv.NewWriter(&buffer)
	_ = writer.Write([]string{"row", "column", "code", "reason"})
	for _, entry := range append(append([]reportEntry(nil), r.warnings...), r.entries...) {
		_ = writer.Write([]string{
			strconv.Itoa(entry.Row), entry.Column, entry.Code, entry.Reason,
		})
	}
	writer.Flush()
	return &buffer
}

// fieldNames maps every field id to its name, so a diagnostic that carries a
// field id can be reported against the column the caller wrote.
func fieldNames(fields []data.Field) map[string]string {
	out := make(map[string]string, len(fields))
	for _, field := range fields {
		out[field.ID] = field.Name
	}
	return out
}

// entriesOf turns one row rejection into the report lines it deserves. A
// validation error carries one diagnostic per field; a row-scope or read-only
// rejection names the row itself. The code and the message are never invented:
// they are what the write path would have returned.
func entriesOf(err error, names map[string]string) []reportEntry {
	typed, ok := errs.As(err)
	if !ok {
		return []reportEntry{{Code: "internal.error", Reason: "the row could not be validated"}}
	}
	if typed.Code == "validation.duplicate_value" {
		return []reportEntry{{
			Column: names[stringOf(typed.Details, "field")],
			Code:   typed.Code,
			Reason: typed.Message,
		}}
	}
	switch fields := typed.Details["fields"].(type) {
	case []map[string]any:
		out := make([]reportEntry, 0, len(fields))
		for _, item := range fields {
			out = append(out, reportEntry{
				Column: names[stringOf(item, "field")],
				Code:   typed.Code,
				Reason: stringOf(item, "reason"),
			})
		}
		if len(out) > 0 {
			return out
		}
	case []string:
		out := make([]reportEntry, 0, len(fields))
		for _, fieldID := range fields {
			out = append(out, reportEntry{
				Column: names[fieldID],
				Code:   typed.Code,
				Reason: typed.Message,
			})
		}
		if len(out) > 0 {
			return out
		}
	}
	return []reportEntry{{Code: typed.Code, Reason: typed.Message}}
}

// stringOf reads a string member of a diagnostic map.
func stringOf(values map[string]any, key string) string {
	value, _ := values[key].(string)
	return value
}
