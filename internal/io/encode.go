package io

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"

	"github.com/bitnp/onp-backend/internal/cellform"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/records"
)

// encoder writes one export format: the header once, one record at a time and
// the closing bytes at the end. Every method appends to the reader's buffer or,
// for a spreadsheet, hands the row to a writer that spills to disk; either way
// one row is the largest unit the pipeline holds.
type encoder interface {
	header(columns []data.Field) error
	row(columns []data.Field, record records.Record) error
	footer() error
	// close releases what the encoder opened. The reader calls it once the last
	// byte was served or the export failed.
	close()
}

// newEncoder builds the encoder of one format. The reader only calls it with a
// format the plan already validated.
func newEncoder(format string, buf *bytes.Buffer) encoder {
	switch format {
	case FormatJSON:
		return &jsonEncoder{buf: buf, first: true}
	case FormatXLSX:
		return &xlsxEncoder{buf: buf}
	default:
		return &csvEncoder{buf: buf, writer: csv.NewWriter(buf)}
	}
}

// csvEncoder writes an RFC 4180 CSV: one header row of field names and one row
// per record, with the stored cell values and the writer's quoting.
type csvEncoder struct {
	buf    *bytes.Buffer
	writer *csv.Writer
}

func (e *csvEncoder) header(columns []data.Field) error {
	names := make([]string, len(columns))
	for index, field := range columns {
		names[index] = field.Name
	}
	return e.write(names)
}

func (e *csvEncoder) row(columns []data.Field, record records.Record) error {
	cells := make([]string, len(columns))
	for index, field := range columns {
		cells[index] = csvCell(field, record.Data[field.ID])
	}
	return e.write(cells)
}

func (e *csvEncoder) write(record []string) error {
	if err := e.writer.Write(record); err != nil {
		return errs.Internal(fmt.Errorf("encode csv row: %w", err))
	}
	e.writer.Flush()
	if err := e.writer.Error(); err != nil {
		return errs.Internal(fmt.Errorf("encode csv row: %w", err))
	}
	return nil
}

// footer is empty: a CSV has no closing bytes.
func (e *csvEncoder) footer() error { return nil }

// close is empty: a CSV encoder opens nothing.
func (e *csvEncoder) close() {}

// jsonEncoder writes one JSON array whose objects are keyed by field id. Every
// column is present in every object (null when the record carries no value), so
// the file describes the same shape the CSV header does.
type jsonEncoder struct {
	buf   *bytes.Buffer
	first bool
}

func (e *jsonEncoder) header([]data.Field) error {
	e.buf.WriteString("[")
	return nil
}

func (e *jsonEncoder) row(columns []data.Field, record records.Record) error {
	item := make(map[string]any, len(columns))
	for _, field := range columns {
		value, present := record.Data[field.ID]
		if !present {
			item[field.ID] = nil
			continue
		}
		item[field.ID] = exportValue(value)
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return errs.Internal(fmt.Errorf("encode json row: %w", err))
	}
	if e.first {
		e.first = false
		e.buf.WriteByte('\n')
	} else {
		e.buf.WriteString(",\n")
	}
	e.buf.Write(raw)
	return nil
}

func (e *jsonEncoder) footer() error {
	e.buf.WriteString("\n]\n")
	return nil
}

// close is empty: a JSON encoder opens nothing.
func (e *jsonEncoder) close() {}

// exportValue returns the value of one cell as the JSON encoder writes it.
//
// A JSON member states the stored form and nothing else: a relation cell is its
// target id, a multi-value cell an array of them, a number the canonical decimal
// as a string. The field is not needed because none of those facts depends on
// it: the formula neutralisation is a spreadsheet rule, not a JSON one.
func exportValue(value any) any {
	wire, err := cellform.ToWire(data.Field{}, value, cellform.FormatJSON)
	if err != nil {
		// A JSON member can carry anything, so nothing is refused here: a value
		// the module cannot name leaves as it arrived.
		return value
	}
	return wire
}

// csvCell renders one stored value as a CSV cell. A CSV cell is text by
// definition, so the module renders every stored shape as one and this cannot
// fail.
func csvCell(field data.Field, value any) string {
	wire, _ := cellform.ToWire(field, value, cellform.FormatCSV)
	text, _ := wire.(string)
	return text
}
