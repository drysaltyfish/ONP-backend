package io

import (
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/xuri/excelize/v2"
)

// maxExcelSerial is the last serial the 1900 date system can express:
// 9999-12-31. A larger number in a date column is not a serial, so it is
// handed to the field validator as text instead of being read as a date.
const maxExcelSerial = 2958466

// xlsxSource is one open xlsx import: the workbook, the row iterator of the
// selected worksheet and the resolved columns. Rows are pulled one at a time
// through excelize's streaming reader, so a hundred-thousand-row workbook never
// has to fit in memory.
type xlsxSource struct {
	file    *os.File
	book    *excelize.File
	rows    *excelize.Rows
	columns []column
	opts    cellOptions
	// width is the number of header cells. A data row may have fewer (a
	// trailing empty cell is not written) but never more.
	width int
	// row is the one-based ordinal of the last data row read; a blank row is
	// skipped and does not consume an ordinal.
	row int
}

// openXlsxSource opens one staged xlsx workbook, selects the worksheet and
// binds its header to the given fields. The caller closes the result.
func openXlsxSource(path, sheet string, fields []data.Field, mapping map[string]string, ignoreUnknown bool) (*xlsxSource, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errFileMissing()
		}
		return nil, err
	}
	book, err := excelize.OpenReader(file)
	if err != nil {
		file.Close()
		return nil, errFileInvalid("the file is not a readable xlsx workbook")
	}
	chosen, err := selectSheet(book.GetSheetList(), sheet)
	if err != nil {
		book.Close()
		file.Close()
		return nil, err
	}
	iterator, err := book.Rows(chosen)
	if err != nil {
		book.Close()
		file.Close()
		return nil, errFileInvalid("the worksheet cannot be read")
	}
	src := &xlsxSource{file: file, book: book, rows: iterator}
	if props, propsErr := book.GetWorkbookProps(); propsErr == nil && props.Date1904 != nil {
		src.opts.date1904 = *props.Date1904
	}
	header, ok, err := readXlsxRow(iterator)
	if err != nil {
		src.close()
		return nil, err
	}
	if !ok {
		src.close()
		return nil, errFileInvalid("the file has no readable header row")
	}
	columns, err := resolveMapping(header, fields, mapping, ignoreUnknown)
	if err != nil {
		src.close()
		return nil, err
	}
	src.columns = columns
	src.width = len(header)
	return src, nil
}

// selectSheet resolves the worksheet of the request. A workbook with several
// worksheets requires an explicit choice: importing the wrong sheet silently is
// worse than asking.
func selectSheet(names []string, sheet string) (string, error) {
	if len(names) == 0 {
		return "", errFileInvalid("the workbook has no worksheet")
	}
	if sheet == "" {
		if len(names) > 1 {
			return "", errSheetRequired(names)
		}
		return names[0], nil
	}
	for _, name := range names {
		if name == sheet {
			return name, nil
		}
	}
	return "", errSheetNotFound(sheet, names)
}

// readXlsxRow returns the next non-blank row of the iterator. ok is false at
// the end of the sheet; a row whose cells are all empty is skipped entirely, so
// an empty line of a spreadsheet never becomes a record or a report row.
func readXlsxRow(iterator *excelize.Rows) ([]string, bool, error) {
	for iterator.Next() {
		cells, err := iterator.Columns(excelize.Options{RawCellValue: true})
		if err != nil {
			return nil, false, errFileInvalid("a row of the worksheet cannot be read")
		}
		// A row is stored without its trailing empty cells; the header decides
		// the width, so a missing tail is simply an empty cell.
		for len(cells) > 0 && cells[len(cells)-1] == "" {
			cells = cells[:len(cells)-1]
		}
		if len(cells) == 0 {
			continue
		}
		return cells, true, nil
	}
	return nil, false, nil
}

// next returns the next data row.
func (s *xlsxSource) next() ([]rowCell, bool, error) {
	cells, ok, err := readXlsxRow(s.rows)
	if err != nil || !ok {
		return nil, false, err
	}
	if len(cells) > s.width {
		return nil, false, errRowInvalid(s.row+1, "the row has more cells than the header")
	}
	s.row++
	row := make([]rowCell, s.width)
	for index, text := range cells {
		row[index] = rowCell{Text: text, Number: isNumberCell(text)}
	}
	return row, true, nil
}

// values converts one row into the field-id keyed values the write path
// normalizes.
func (s *xlsxSource) values(cells []rowCell) (map[string]any, *cellError) {
	return rowValues(s.columns, cells, s.opts)
}

// resolvedMapping is the header to field id binding of this source.
func (s *xlsxSource) resolvedMapping() map[string]string { return mappingOf(s.columns) }

// count reads the remaining rows and stops as soon as the limit is exceeded.
func (s *xlsxSource) count(limit int64) (int64, error) {
	var rows int64
	for {
		_, ok, err := s.next()
		if err != nil {
			return rows, err
		}
		if !ok {
			return rows, nil
		}
		rows++
		if limit > 0 && rows > limit {
			return rows, errRowsExceeded(rows, limit)
		}
	}
}

// at is the one-based ordinal of the last data row read.
func (s *xlsxSource) at() int { return s.row }

// close releases the workbook, the row iterator and the staged file. excelize
// keeps extracted worksheet XML in temporary files, so the workbook must be
// closed even when the header was the only thing read.
func (s *xlsxSource) close() error {
	if s.rows != nil {
		_ = s.rows.Close()
		s.rows = nil
	}
	var err error
	if s.book != nil {
		err = s.book.Close()
		s.book = nil
	}
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	return err
}

// isNumberCell reports whether a raw cell value is the stored form of a number
// cell. excelize returns a numeric cell as its exact stored decimal, which never
// carries leading zeros, so a text cell such as 00123 stays text.
func isNumberCell(text string) bool {
	if text == "" {
		return false
	}
	body := text
	if body[0] == '-' {
		body = body[1:]
	}
	if body == "" || (body[0] == '0' && len(body) > 1 && body[1] != '.') {
		return false
	}
	_, ok := canonicalNumberText(text)
	return ok
}

// canonicalNumberText rewrites a stored number cell as a canonical decimal. A
// spreadsheet may store a large number in exponent form, which the field
// validator does not accept; the rest is already canonical and is returned
// unchanged so its digits are not put through a float.
func canonicalNumberText(text string) (string, bool) {
	if _, err := strconv.ParseFloat(text, 64); err != nil {
		return "", false
	}
	if strings.ContainsAny(text, "eE") {
		parsed, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return "", false
		}
		return strconv.FormatFloat(parsed, 'f', -1, 64), true
	}
	return text, true
}
