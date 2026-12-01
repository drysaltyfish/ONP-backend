package io

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/xuri/excelize/v2"
)

// The worksheet export writes into one worksheet of one workbook, so the
// client opens a file with a name instead of a sheet called Sheet1.
const xlsxSheetName = "数据"

// The Excel number format codes of the native date cells. They are the display
// form of the cell, not the storage form: the value stays a date serial.
const (
	excelDateFormat     = "yyyy-mm-dd"
	excelDateTimeFormat = "yyyy-mm-dd hh:mm:ss"
)

const (
	// xlsxSampleRows bounds the rows the encoder holds before it fixes the
	// column widths. The stream writer only accepts a column width before the
	// first row is written, so the widths are estimated from the header and this
	// many data rows; a longer file is written row by row and never buffered.
	xlsxSampleRows = 200
	// minColumnWidth and maxColumnWidth bound the estimated width in
	// characters. A wide cap keeps one long note from pushing every other
	// column off the screen.
	minColumnWidth = 6
	maxColumnWidth = 60
)

// xlsxStyles are the cell styles one workbook needs: a bold header and the two
// date formats.
type xlsxStyles struct {
	header   int
	date     int
	datetime int
}

// xlsxEncoder writes one spreadsheet export. Rows are handed to excelize's
// stream writer as they arrive, which spills the worksheet XML to temporary
// files, so the export holds one row plus the column-width sample and never the
// table.
type xlsxEncoder struct {
	buf     *bytes.Buffer
	book    *excelize.File
	stream  *excelize.StreamWriter
	columns []data.Field
	styles  xlsxStyles
	// widths is the estimated display width of every column, in characters.
	widths []int
	// pending is the sample window held back until the widths are fixed.
	pending [][]any
	// nextRow is the worksheet row the next data row is written to; the header
	// occupies row one.
	nextRow int
	started bool
	closed  bool
}

// header prepares the workbook, the styles and the column widths. The header
// row itself is written once the sample window ends, because the widths must be
// set before the first row reaches the stream writer.
func (e *xlsxEncoder) header(columns []data.Field) error {
	e.columns = columns
	e.nextRow = 2
	e.widths = make([]int, len(columns))
	book := excelize.NewFile()
	sheet := book.GetSheetName(0)
	if err := book.SetSheetName(sheet, xlsxSheetName); err != nil {
		_ = book.Close()
		return errs.Internal(fmt.Errorf("encode xlsx: %w", err))
	}
	styles, err := newXlsxStyles(book)
	if err != nil {
		_ = book.Close()
		return errs.Internal(fmt.Errorf("encode xlsx: %w", err))
	}
	stream, err := book.NewStreamWriter(xlsxSheetName)
	if err != nil {
		_ = book.Close()
		return errs.Internal(fmt.Errorf("encode xlsx: %w", err))
	}
	e.book, e.stream, e.styles = book, stream, styles
	for index, field := range columns {
		e.widths[index] = displayWidth(field.Name)
	}
	return nil
}

// newXlsxStyles creates the three styles of the export.
func newXlsxStyles(book *excelize.File) (xlsxStyles, error) {
	header, err := book.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	if err != nil {
		return xlsxStyles{}, err
	}
	date, err := book.NewStyle(&excelize.Style{CustomNumFmt: formatPtr(excelDateFormat)})
	if err != nil {
		return xlsxStyles{}, err
	}
	datetime, err := book.NewStyle(&excelize.Style{CustomNumFmt: formatPtr(excelDateTimeFormat)})
	if err != nil {
		return xlsxStyles{}, err
	}
	return xlsxStyles{header: header, date: date, datetime: datetime}, nil
}

// row converts one record into the cells of the file, measures them and either
// buffers them in the sample window or writes them straight out.
func (e *xlsxEncoder) row(columns []data.Field, record records.Record) error {
	cells := make([]any, len(columns))
	for index, field := range columns {
		cells[index] = e.cell(field, record.Data[field.ID])
	}
	e.measure(cells)
	if e.started {
		return e.writeRow(cells)
	}
	e.pending = append(e.pending, cells)
	if len(e.pending) >= xlsxSampleRows {
		return e.start()
	}
	return nil
}

// footer fixes what is left, closes the worksheet and writes the workbook into
// the artifact buffer.
func (e *xlsxEncoder) footer() error {
	if err := e.start(); err != nil {
		return err
	}
	if err := e.stream.Flush(); err != nil {
		return errs.Internal(fmt.Errorf("encode xlsx: %w", err))
	}
	if err := e.book.Write(e.buf); err != nil {
		return errs.Internal(fmt.Errorf("encode xlsx: %w", err))
	}
	e.close()
	return nil
}

// start sets the column widths, writes the header and drains the sample window.
// It is idempotent and runs at the latest in footer, so a file with fewer rows
// than the window still gets its widths.
func (e *xlsxEncoder) start() error {
	if e.started {
		return nil
	}
	e.started = true
	for index, width := range e.widths {
		if err := e.stream.SetColWidth(index+1, index+1, columnWidth(width)); err != nil {
			return errs.Internal(fmt.Errorf("encode xlsx: %w", err))
		}
	}
	header := make([]any, len(e.columns))
	for index, field := range e.columns {
		header[index] = excelize.Cell{Value: field.Name, StyleID: e.styles.header}
	}
	if err := e.stream.SetRow(xlsxCellName(1, 1), header); err != nil {
		return errs.Internal(fmt.Errorf("encode xlsx: %w", err))
	}
	for _, cells := range e.pending {
		if err := e.writeRow(cells); err != nil {
			return err
		}
	}
	e.pending = nil
	return nil
}

// writeRow appends one row to the worksheet.
func (e *xlsxEncoder) writeRow(cells []any) error {
	cell, err := excelize.CoordinatesToCellName(1, e.nextRow)
	if err != nil {
		return errs.Internal(fmt.Errorf("encode xlsx: %w", err))
	}
	if err := e.stream.SetRow(cell, cells); err != nil {
		return errs.Internal(fmt.Errorf("encode xlsx: %w", err))
	}
	e.nextRow++
	return nil
}

// cell renders one stored value as the cell of the file. Numbers are numeric
// cells, dates and date-times are date cells with their own format, and only a
// text cell carries text - which is why a text value such as 00123 keeps its
// leading zeros.
func (e *xlsxEncoder) cell(field data.Field, value any) any {
	switch typed := value.(type) {
	case nil:
		return nil
	case link.Summary:
		// The read pipeline expands a link into a summary; the file carries the
		// stored target id, like the CSV and JSON exports.
		return typed.ID
	case bool:
		return typed
	case []any:
		parts := make([]string, len(typed))
		for index, item := range typed {
			parts[index] = csvCell(field, item)
		}
		return strings.Join(parts, ",")
	case string:
		return e.textCell(field, typed)
	}
	// A number or a date that reached the file as a typed Go value (an
	// auto-number counter, a derived cell) is still a native cell.
	switch fieldtype.Default().Kind(field.Type) {
	case fieldtype.KindDecimal, fieldtype.KindInteger:
		return numericCell(value)
	case fieldtype.KindTimestamp:
		if at, ok := value.(time.Time); ok {
			return excelize.Cell{Value: at.UTC(), StyleID: e.styles.datetime}
		}
	}
	return csvCell(field, value)
}

// textCell renders a text value, or the native cell of a typed field.
func (e *xlsxEncoder) textCell(field data.Field, text string) any {
	if text == "" {
		return nil
	}
	switch fieldtype.Default().Kind(field.Type) {
	case fieldtype.KindDecimal, fieldtype.KindInteger:
		return numericValue(text)
	case fieldtype.KindDate:
		if at, layout, ok := parseDateText(text); ok {
			style := e.styles.datetime
			if layout == "date" && !isDateTimeField(field) {
				style = e.styles.date
			}
			return excelize.Cell{Value: at, StyleID: style}
		}
	case fieldtype.KindTimestamp:
		if at, layout, ok := parseDateText(text); ok {
			style := e.styles.datetime
			if layout == "date" {
				style = e.styles.date
			}
			return excelize.Cell{Value: at, StyleID: style}
		}
	}
	return text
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
	// A value the sheet cannot hold as a number stays text instead of being
	// rounded away.
	return text
}

// numericCell renders a number another reader already typed.
func numericCell(value any) any {
	switch typed := value.(type) {
	case int:
		return int64(typed)
	case int64, float64:
		return typed
	case json.Number:
		return numericValue(typed.String())
	default:
		return numericValue(fmt.Sprint(typed))
	}
}

// parseDateText parses a stored date or date-time. The second result is the
// kind of the parsed value: a date-only or a date-time cell.
func parseDateText(text string) (time.Time, string, bool) {
	for _, layout := range []string{fieldtype.TimestampLayout, fieldtype.DateLayout, time.RFC3339, "2006-01-02 15:04:05"} {
		if at, err := time.Parse(layout, text); err == nil {
			if layout == fieldtype.DateLayout {
				return at.UTC(), "date", true
			}
			return at.UTC(), "datetime", true
		}
	}
	return time.Time{}, "", false
}

// measure widens the column widths with one row of the sample window.
func (e *xlsxEncoder) measure(cells []any) {
	for index, value := range cells {
		if index >= len(e.widths) {
			return
		}
		if width := cellWidth(value); width > e.widths[index] {
			e.widths[index] = width
		}
	}
}

// cellWidth estimates the display width one cell needs.
func cellWidth(value any) int {
	switch typed := value.(type) {
	case nil:
		return 0
	case string:
		return displayWidth(typed)
	case bool:
		return 5
	case int64:
		return len(strconv.FormatInt(typed, 10))
	case int:
		return len(strconv.Itoa(typed))
	case float64:
		return len(strconv.FormatFloat(typed, 'f', -1, 64))
	case excelize.Cell:
		switch inner := typed.Value.(type) {
		case time.Time:
			// A date-time cell is the widest form a date value can take.
			return len(excelDateTimeFormat)
		default:
			return cellWidth(inner)
		}
	default:
		return displayWidth(fmt.Sprint(value))
	}
}

// displayWidth counts the characters of a cell, with a wide (CJK) rune taking
// two columns.
func displayWidth(text string) int {
	width := 0
	for _, r := range text {
		if isWideRune(r) {
			width += 2
			continue
		}
		width++
	}
	return width
}

// isWideRune reports whether a rune is rendered in two columns by a
// spreadsheet.
func isWideRune(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115F, // Hangul Jamo
		r >= 0x2E80 && r <= 0xA4CF, // CJK radicals, Kana, Hangul, CJK unified
		r >= 0xAC00 && r <= 0xD7A3, // Hangul syllables
		r >= 0xF900 && r <= 0xFAFF, // CJK compatibility ideographs
		r >= 0xFE30 && r <= 0xFE6F, // CJK compatibility forms
		r >= 0xFF00 && r <= 0xFF60, // full-width forms
		r >= 0xFFE0 && r <= 0xFFE6,
		r >= 0x20000 && r <= 0x3FFFD: // CJK extension planes
		return true
	default:
		return false
	}
}

// columnWidth clamps an estimated width to the bounds of the sheet and leaves
// room for the cell padding.
func columnWidth(width int) float64 {
	if width < minColumnWidth {
		width = minColumnWidth
	}
	if width > maxColumnWidth {
		width = maxColumnWidth
	}
	return float64(width) + 1
}

// xlsxCellName names one cell of the worksheet.
func xlsxCellName(col, row int) string {
	name, err := excelize.CoordinatesToCellName(col, row)
	if err != nil {
		// The coordinates are generated here, so an error is unreachable; the
		// fallback keeps a broken name from panicking mid-export.
		return "A1"
	}
	return name
}

// close releases the workbook and the temporary files it extracted.
func (e *xlsxEncoder) close() {
	if e.closed || e.book == nil {
		return
	}
	e.closed = true
	_ = e.book.Close()
}

// formatPtr is the pointer a style option requires.
func formatPtr(format string) *string { return &format }
