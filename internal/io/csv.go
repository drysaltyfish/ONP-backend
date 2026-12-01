package io

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/cellform"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/xuri/excelize/v2"
)

// bom is the UTF-8 byte order mark a spreadsheet application writes in front of
// the header row. It is not part of the first header cell.
const bom = "\ufeff"

// column binds one file header to one writable field.
type column struct {
	// Header is the file's header cell, exactly as it appears after the BOM.
	Header string
	Field  data.Field
	// Cell is the position of this header in the file. It is not the position of
	// the column in this list: a header the mapping skips (an unknown column, a
	// server-maintained one, a repeated one) keeps the cells after it in their
	// own column instead of shifting them left.
	Cell int
}

// headerWarning is one conflict of the header row a derived mapping resolved
// without refusing the file: the first column keeps the field and the dry run
// reports what the mapping skipped.
type headerWarning struct {
	// Header is the file's header cell the conflict is about.
	Header string
	// Reason is the human-readable explanation for the report.
	Reason string
}

// rowCell is one cell of a data row as the file states it. A CSV cell is text
// and nothing else; an xlsx cell may additionally be stored as a number, which
// is what makes a date serial and a scientific notation distinguishable from a
// text cell that happens to look numeric.
type rowCell struct {
	// Text is the cell exactly as the file states it.
	Text string
	// Number reports that the file stores the cell as a number. It is only set
	// by the xlsx reader, whose raw values are the stored numbers of the sheet.
	Number bool
}

// rowSource is one open import file: its resolved columns and a streaming row
// reader. The CSV and the xlsx readers both implement it, so the job handler
// (dry run and confirm) is written once instead of once per format.
type rowSource interface {
	// next returns the next data row. The second result is false at the end of
	// the file; blank rows are skipped by the reader.
	next() ([]rowCell, bool, error)
	// values converts one row into the field-id keyed values the write path
	// normalizes.
	values(cells []rowCell) (map[string]any, *cellError)
	// resolvedMapping is the header to field id binding of this source.
	resolvedMapping() map[string]string
	// warnings lists the header conflicts the mapping resolved without
	// refusing the file; the dry run reports them.
	warnings() []headerWarning
	// count reads the remaining rows and stops as soon as limit is exceeded.
	count(limit int64) (int64, error)
	// close releases the staged file and whatever the reader opened.
	close() error
	// at is the one-based ordinal of the last data row read; the header is row
	// zero.
	at() int
}

// cellError is one cell the file cannot express as a value of its field. The
// header is reported instead of the field id because the caller wrote the file.
type cellError struct {
	Column string
	Reason string
}

// Error implements error.
func (e *cellError) Error() string { return e.Column + ": " + e.Reason }

// csvSource is one open CSV import: the resolved columns and a streaming row
// reader over the staged file. Rows are converted one at a time, so a
// hundred-thousand-row file never has to fit in memory.
type csvSource struct {
	file    *os.File
	reader  *csv.Reader
	columns []column
	// conflicts holds the header conflicts the mapping resolved.
	conflicts []headerWarning
	// width is the number of cells of the header row. Every data row must have
	// exactly that many cells.
	width int
	// row is the one-based ordinal of the last data row read; the header is row
	// zero.
	row int
}

// openSource opens one staged upload in the given format and binds its header
// to the given fields. The caller closes the result. xlsx is the only format
// with more than one addressable table, hence the sheet argument.
func openSource(path, format, sheet string, fields []data.Field, mapping map[string]string, ignoreUnknown bool, registry *fieldtype.Registry) (rowSource, error) {
	if format == FormatXLSX {
		return openXlsxSource(path, sheet, fields, mapping, ignoreUnknown, registry)
	}
	return openCSVSource(path, fields, mapping, ignoreUnknown, registry)
}

// openCSVSource opens one staged CSV file and binds its header to the given
// fields. The caller closes the result.
func openCSVSource(path string, fields []data.Field, mapping map[string]string, ignoreUnknown bool, registry *fieldtype.Registry) (*csvSource, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errFileMissing()
		}
		return nil, err
	}
	buffered := bufio.NewReader(file)
	if mark, peekErr := buffered.Peek(len(bom)); peekErr == nil && string(mark) == bom {
		_, _ = buffered.Discard(len(bom))
	}
	reader := csv.NewReader(buffered)
	// The width is checked here so a short or long row is reported against its
	// own row number instead of the reader's byte offset.
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if err != nil {
		file.Close()
		return nil, errFileInvalid("the file has no readable header row")
	}
	columns, conflicts, err := resolveMapping(header, fields, mapping, ignoreUnknown, registry)
	if err != nil {
		file.Close()
		return nil, err
	}
	return &csvSource{
		file: file, reader: reader, columns: columns, conflicts: conflicts,
		width: len(header),
	}, nil
}

// close releases the staged file.
func (s *csvSource) close() error { return s.file.Close() }

// next returns the next raw data row. The second result is false at the end of
// the file.
func (s *csvSource) next() ([]rowCell, bool, error) {
	record, err := s.reader.Read()
	if errors.Is(err, io.EOF) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, s.parseError(err)
	}
	s.row++
	if len(record) != s.width {
		return nil, false, errRowInvalid(s.row, "the row has a different number of cells than the header")
	}
	cells := make([]rowCell, len(record))
	for index, text := range record {
		cells[index] = rowCell{Text: text}
	}
	return cells, true, nil
}

// values converts one raw row into the field-id keyed values the write path
// normalizes.
func (s *csvSource) values(cells []rowCell) (map[string]any, *cellError) {
	return rowValues(s.columns, cells, cellOptions{format: cellform.FormatCSV})
}

// resolvedMapping is the header to field id binding of this source. The job
// stores it, so it never has to re-derive which header feeds which field.
func (s *csvSource) resolvedMapping() map[string]string {
	return mappingOf(s.columns)
}

// warnings lists the header conflicts the mapping resolved.
func (s *csvSource) warnings() []headerWarning { return s.conflicts }

// at is the one-based ordinal of the last data row read.
func (s *csvSource) at() int { return s.row }

// count reads the whole file and returns the number of data rows. It stops as
// soon as the limit is exceeded, so an enormous file is refused without being
// parsed to the end.
func (s *csvSource) count(limit int64) (int64, error) {
	var rows int64
	for {
		_, err := s.reader.Read()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return rows, s.parseError(err)
		}
		rows++
		if limit > 0 && rows > limit {
			return rows, errRowsExceeded(rows, limit)
		}
	}
}

// parseError classifies a reader failure. A CSV syntax error is a client
// mistake reported against the row the reader was on.
func (s *csvSource) parseError(err error) error {
	var parseErr *csv.ParseError
	if errors.As(err, &parseErr) {
		return errRowInvalid(s.row+1, parseErr.Error())
	}
	return err
}

// cellOptions is the file-level context of a cell conversion. Only a workbook
// carries dates as serial numbers, so the flag belongs to the source and not
// to the individual cell.
type cellOptions struct {
	// date1904 reports that the workbook uses the 1904 date system.
	date1904 bool
	// format is the wire format the file was written in. A CSV cell is text and
	// an xlsx cell may be native, which is the one difference the cell module
	// cannot see from the value alone.
	format cellform.Format
}

// rowValues converts one raw row into the field-id keyed values the write path
// normalizes. An empty cell is "no value", which is the same as an absent
// member: it never clears anything and never satisfies a required field.
func rowValues(columns []column, cells []rowCell, opts cellOptions) (map[string]any, *cellError) {
	row := make(map[string]any, len(columns))
	for _, col := range columns {
		if col.Cell >= len(cells) {
			break
		}
		value, err := cellValue(col.Field, cells[col.Cell], opts)
		if err != nil {
			return nil, &cellError{Column: col.Header, Reason: err.Error()}
		}
		if value != nil {
			row[col.Field.ID] = value
		}
	}
	return row, nil
}

// mappingOf is the header to field id binding of one resolved column list. A
// job stores it, so it never has to re-derive which header feeds which field.
func mappingOf(columns []column) map[string]string {
	out := make(map[string]string, len(columns))
	for _, col := range columns {
		out[col.Header] = col.Field.ID
	}
	return out
}

// cellValue converts one cell into the value the field type normalizes.
//
// The cell module decides what the file states (a text, a list, a checkbox); the
// two facts only a workbook has stay here, because they are constraints of the
// file format and not of the cell shape: a numeric cell is the stored decimal of
// the number, and a date is a serial number of the workbook's date system.
func cellValue(field data.Field, cell rowCell, opts cellOptions) (any, error) {
	text := cell.Text
	if text == "" {
		return nil, nil
	}
	if cell.Number {
		if date, ok := serialDate(field, text, opts); ok {
			return cellform.FromWire(field, date, opts.format)
		}
		if canonical, ok := cellform.CanonicalNumber(text); ok {
			return cellform.FromWire(field, json.Number(canonical), opts.format)
		}
	}
	return cellform.FromWire(field, strings.TrimSpace(text), opts.format)
}

// serialDate reads one workbook date cell: the serial number the sheet stores
// becomes the instant it names, so a date is never guessed from a text cell that
// happens to look like one.
func serialDate(field data.Field, text string, opts cellOptions) (cellform.DateTime, bool) {
	if !cellform.IsDateField(field.Type) {
		return cellform.DateTime{}, false
	}
	serial, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || serial < 1 || serial >= maxExcelSerial {
		return cellform.DateTime{}, false
	}
	at, err := excelize.ExcelDateToTime(serial, opts.date1904)
	if err != nil {
		return cellform.DateTime{}, false
	}
	return cellform.DateTime{At: at.UTC(), DateOnly: !isDateTimeField(field)}, true
}

// isDateTimeField reports whether a date field stores a date-time rather than a
// date-only value.
func isDateTimeField(field data.Field) bool {
	format, _ := field.Property["format"].(string)
	return format == "datetime"
}

// resolveMapping binds every header of the file to one writable field.
//
// mapping is header -> field id (a field name is accepted too, so a file
// exported with field names can be imported back unchanged). An empty mapping
// derives the binding from the field names, which is the common case of a file
// whose header row carries the table's own column names.
//
// The result is the column order of the file; the write path only ever sees
// field ids, so a header can never reach the database.
func resolveMapping(header []string, fields []data.Field, mapping map[string]string, ignoreUnknown bool, registry *fieldtype.Registry) ([]column, []headerWarning, error) {
	var conflicts []headerWarning
	byID := make(map[string]data.Field, len(fields))
	byName := make(map[string]data.Field, len(fields))
	for _, field := range fields {
		byID[field.ID] = field
		byName[strings.TrimSpace(field.Name)] = field
	}
	derived := len(mapping) == 0
	if !derived {
		// A mapping entry for a header the file does not have is a client
		// mistake: ignoring it would import a file the caller did not describe.
		var orphan []map[string]any
		known := make(map[string]struct{}, len(header))
		for _, name := range header {
			known[strings.TrimSpace(name)] = struct{}{}
		}
		for name := range mapping {
			if _, ok := known[strings.TrimSpace(name)]; !ok {
				orphan = append(orphan, errs.FieldError(name, "the file has no such header"))
			}
		}
		if len(orphan) > 0 {
			return nil, nil, errMappingInvalid("the mapping names a header the file does not have", sortedDiagnostics(orphan))
		}
	}
	var columns []column
	used := make(map[string]string, len(fields))
	// byHeader remembers which header text was already bound to a field, so a
	// header the file repeats is told apart from two headers a mapping points at
	// the same field: the first is a conflict of the file, the second a mistake
	// of the caller.
	byHeader := make(map[string]string, len(header))
	var problems []map[string]any
	for position, name := range header {
		trimmed := strings.TrimSpace(name)
		target, mapped := mapping[name]
		if !mapped {
			target, mapped = mapping[trimmed]
		}
		var field data.Field
		var found bool
		if mapped {
			field, found = byID[target]
			if !found {
				field, found = byName[strings.TrimSpace(target)]
			}
			if !found {
				problems = append(problems, errs.FieldError(trimmed, "the mapping names an unknown field: "+target))
				continue
			}
		} else {
			field, found = byName[trimmed]
			if !found {
				if ignoreUnknown {
					continue
				}
				problems = append(problems, errs.FieldError(trimmed, "the header maps to no field"))
				continue
			}
		}
		if isServerAssigned(field, registry) {
			// A server-maintained column is not importable: the write path would
			// reject every row with field.readonly, so the file is refused once
			// instead of ten thousand times. A derived mapping skips it
			// silently, because a file exported from the same table carries
			// these columns by construction.
			if mapped {
				problems = append(problems, errs.FieldError(trimmed, "the field is maintained by the server: "+field.Name))
			}
			continue
		}
		if other, duplicate := used[field.ID]; duplicate {
			// The file repeats a header text: the first column keeps the field
			// and the dry run reports the rest, instead of silently binding the
			// last one. Two different headers that a mapping points at the same
			// field is a mistake of the caller, not a conflict of the file.
			if _, repeated := byHeader[trimmed]; repeated {
				conflicts = append(conflicts, headerWarning{
					Header: trimmed,
					Reason: "the header repeats column " + other + "; the first column is used",
				})
				continue
			}
			problems = append(problems, errs.FieldError(trimmed, "the field is already mapped from header "+other+": "+field.Name))
			continue
		}
		used[field.ID] = trimmed
		byHeader[trimmed] = field.ID
		columns = append(columns, column{Header: trimmed, Field: field, Cell: position})
	}
	if len(problems) > 0 {
		return nil, nil, errMappingInvalid("the header row cannot be mapped to fields", sortedDiagnostics(problems))
	}
	if len(columns) == 0 {
		return nil, nil, errMappingInvalid("no column of the file maps to a field", nil)
	}
	// A required field without a column can never be satisfied, so the file is
	// refused once instead of failing on every row.
	var missing []map[string]any
	for _, field := range fields {
		if !field.Required || isServerAssigned(field, registry) || field.Type == fieldtype.AutoNumber {
			continue
		}
		if _, ok := used[field.ID]; !ok {
			missing = append(missing, errs.FieldError(field.Name, "the required field has no column"))
		}
	}
	if len(missing) > 0 {
		return nil, nil, errMappingInvalid("a required field has no column in the file", sortedDiagnostics(missing))
	}
	return columns, conflicts, nil
}

// isServerAssigned reports whether a field is written by the server rather than
// by the caller. The declaration comes from the registry of the service that
// opened the file, so the import mapping and the write path agree on which
// types the server maintains.
func isServerAssigned(field data.Field, registry *fieldtype.Registry) bool {
	return field.System || registry.IsServerAssigned(field.Type)
}
