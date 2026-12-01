package io

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/xuri/excelize/v2"
)

// fixtureRegistry is the declaration set of these fixtures: text, date and
// number fields only.
func fixtureRegistry() *fieldtype.Registry { return fieldtype.M1() }

// xlsxFixture writes one workbook to a temporary file and returns its path. The
// fixtures of these tests are small by construction: the volume cases go
// through the export pipeline, not through a hand-built import file.
func xlsxFixture(t *testing.T, build func(book *excelize.File)) string {
	t.Helper()
	book := excelize.NewFile()
	build(book)
	path := filepath.Join(t.TempDir(), "fixture.xlsx")
	if err := book.SaveAs(path); err != nil {
		t.Fatalf("save fixture: %v", err)
	}
	if err := book.Close(); err != nil {
		t.Fatalf("close fixture: %v", err)
	}
	return path
}

// xlsxFixtureError is the API code of an import error.
func xlsxFixtureError(t *testing.T, err error) string {
	t.Helper()
	typed, ok := errs.As(err)
	if !ok {
		t.Fatalf("error %v carries no API code", err)
	}
	return typed.Code
}

// TestOpenXlsxSourceSelectsTheSheet locks the worksheet rule: a workbook with
// several worksheets is refused until the request names one, an unknown name is
// refused with the available names, and a named sheet is the one that is read.
func TestOpenXlsxSourceSelectsTheSheet(t *testing.T) {
	path := xlsxFixture(t, func(book *excelize.File) {
		first := book.GetSheetName(0)
		if err := book.SetSheetName(first, "数据一"); err != nil {
			t.Fatalf("rename sheet: %v", err)
		}
		if _, err := book.NewSheet("数据二"); err != nil {
			t.Fatalf("add sheet: %v", err)
		}
		book.SetCellValue("数据一", "A1", "名称")
		book.SetCellValue("数据一", "A2", "一")
		book.SetCellValue("数据二", "A1", "名称")
		book.SetCellValue("数据二", "A2", "二")
	})
	fields := []data.Field{{ID: "f-name", Name: "名称", Type: fieldtype.Text}}

	if _, err := openXlsxSource(path, "", fields, nil, false, fixtureRegistry()); xlsxFixtureError(t, err) != "validation.sheet_required" {
		t.Fatalf("an ambiguous workbook = %v, want validation.sheet_required", err)
	}
	if _, err := openXlsxSource(path, "不存在", fields, nil, false, fixtureRegistry()); xlsxFixtureError(t, err) != "validation.invalid" {
		t.Fatalf("an unknown sheet = %v, want validation.invalid", err)
	}

	src, err := openXlsxSource(path, "数据二", fields, nil, false, fixtureRegistry())
	if err != nil {
		t.Fatalf("open the named sheet: %v", err)
	}
	defer src.close()
	if got := src.resolvedMapping()["名称"]; got != "f-name" {
		t.Fatalf("mapping = %q, want the field of the header", got)
	}
	row, ok, err := src.next()
	if err != nil || !ok {
		t.Fatalf("next = %v, %t, %v", row, ok, err)
	}
	values, cellErr := src.values(row)
	if cellErr != nil {
		t.Fatalf("values: %v", cellErr)
	}
	if values["f-name"] != "二" {
		t.Fatalf("名称 = %v, want 二 (the second worksheet)", values["f-name"])
	}
}

// TestXlsxSourceConvertsNativeCells is the type contract of the reader: a date
// cell becomes the stored date of the field, a number cell becomes its canonical
// decimal, a text cell keeps its leading zeros, and a blank line is skipped
// without consuming a row number.
func TestXlsxSourceConvertsNativeCells(t *testing.T) {
	at := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	path := xlsxFixture(t, func(book *excelize.File) {
		if err := book.SetSheetName(book.GetSheetName(0), "数据"); err != nil {
			t.Fatalf("rename sheet: %v", err)
		}
		book.SetCellValue("数据", "A1", "日期")
		book.SetCellValue("数据", "B1", "时间")
		book.SetCellValue("数据", "C1", "数量")
		book.SetCellValue("数据", "D1", "备注")
		book.SetCellValue("数据", "A2", at)
		book.SetCellValue("数据", "B2", at)
		book.SetCellValue("数据", "C2", 12.5)
		book.SetCellValue("数据", "D2", "00123")
		// A blank line between two data rows is common in hand-made files.
		book.SetCellValue("数据", "C4", 3)
	})
	fields := []data.Field{
		{ID: "f-date", Name: "日期", Type: fieldtype.Date, Property: map[string]any{"format": "date"}},
		{ID: "f-time", Name: "时间", Type: fieldtype.Date, Property: map[string]any{"format": "datetime"}},
		{ID: "f-qty", Name: "数量", Type: fieldtype.Number},
		{ID: "f-note", Name: "备注", Type: fieldtype.Text},
	}
	src, err := openXlsxSource(path, "数据", fields, nil, false, fixtureRegistry())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer src.close()

	row, ok, err := src.next()
	if err != nil || !ok {
		t.Fatalf("next = %t, %v", ok, err)
	}
	values, cellErr := src.values(row)
	if cellErr != nil {
		t.Fatalf("values: %v", cellErr)
	}
	want := map[string]any{
		"f-date": "2024-01-02",
		"f-time": "2024-01-02T00:00:00Z",
		"f-qty":  "12.5",
		"f-note": "00123",
	}
	for field, expected := range want {
		if values[field] != expected {
			t.Errorf("%s = %v, want %v", field, values[field], expected)
		}
	}
	if src.at() != 1 {
		t.Fatalf("row ordinal = %d, want 1", src.at())
	}

	row, ok, err = src.next()
	if err != nil || !ok {
		t.Fatalf("second next = %t, %v", ok, err)
	}
	values, cellErr = src.values(row)
	if cellErr != nil {
		t.Fatalf("values: %v", cellErr)
	}
	if values["f-qty"] != "3" {
		t.Fatalf("数量 = %v, want 3 across the blank line", values["f-qty"])
	}
	if src.at() != 2 {
		t.Fatalf("row ordinal = %d, want 2 (a blank line is not a data row)", src.at())
	}
}

// TestXlsxSourceRefusesARowWiderThanTheHeader keeps a malformed row a row error
// instead of a silently truncated record.
func TestXlsxSourceRefusesARowWiderThanTheHeader(t *testing.T) {
	path := xlsxFixture(t, func(book *excelize.File) {
		if err := book.SetSheetName(book.GetSheetName(0), "数据"); err != nil {
			t.Fatalf("rename sheet: %v", err)
		}
		book.SetCellValue("数据", "A1", "名称")
		book.SetCellValue("数据", "A2", "甲")
		book.SetCellValue("数据", "C2", "多出来的一列")
	})
	fields := []data.Field{{ID: "f-name", Name: "名称", Type: fieldtype.Text}}
	src, err := openXlsxSource(path, "数据", fields, nil, false, fixtureRegistry())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer src.close()
	if _, _, err := src.next(); err == nil {
		t.Fatal("a row wider than the header was accepted")
	}
}

// TestXlsxSourceRefusesAFileThatIsNotAWorkbook covers the transport mistake: an
// upload labelled xlsx that is not one is a validation failure, not a server
// fault.
func TestXlsxSourceRefusesAFileThatIsNotAWorkbook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-a-workbook.xlsx")
	if err := os.WriteFile(path, []byte("名称,数量\n甲,1\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	fields := []data.Field{{ID: "f-name", Name: "名称", Type: fieldtype.Text}}
	if _, err := openXlsxSource(path, "", fields, nil, false, fixtureRegistry()); xlsxFixtureError(t, err) != "validation.invalid" {
		t.Fatalf("a text file labelled xlsx = %v, want validation.invalid", err)
	}
}

// TestXlsxEncoderKeepsOnlyTheSampleWindow is the memory bound of the export: the
// encoder holds the column-width sample and nothing else, so a file with
// thousands of rows never has its rows in memory twice.
func TestXlsxEncoderKeepsOnlyTheSampleWindow(t *testing.T) {
	var buf bytes.Buffer
	encoder := newEncoder(FormatXLSX, &buf)
	xlsx, ok := encoder.(*xlsxEncoder)
	if !ok {
		t.Fatalf("encoder = %T, want the spreadsheet encoder", encoder)
	}
	columns := exportColumnsFixture()
	if err := encoder.header(columns); err != nil {
		t.Fatalf("header: %v", err)
	}
	const rows = 5000
	for index := 0; index < rows; index++ {
		if err := encoder.row(columns, exportRecord("行", "1")); err != nil {
			t.Fatalf("row %d: %v", index, err)
		}
		if len(xlsx.pending) > xlsxSampleRows {
			t.Fatalf("the encoder buffers %d rows, want at most %d", len(xlsx.pending), xlsxSampleRows)
		}
		if index == xlsxSampleRows && !xlsx.started {
			t.Fatalf("the encoder kept buffering past the sample window")
		}
	}
	if err := encoder.footer(); err != nil {
		t.Fatalf("footer: %v", err)
	}
	encoder.close()

	book, err := excelize.OpenReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("open the workbook: %v", err)
	}
	defer book.Close()
	if got := book.GetSheetList(); len(got) != 1 || got[0] != xlsxSheetName {
		t.Fatalf("sheets = %v, want exactly %q", got, xlsxSheetName)
	}
	total := 0
	rowsIterator, err := book.Rows(xlsxSheetName)
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	defer rowsIterator.Close()
	for rowsIterator.Next() {
		total++
	}
	if total != rows+1 {
		t.Fatalf("the workbook has %d rows, want %d", total, rows+1)
	}
	raw, err := book.GetCellValue(xlsxSheetName, "B2", excelize.Options{RawCellValue: true})
	if err != nil {
		t.Fatalf("read B2: %v", err)
	}
	if raw != "1" {
		t.Fatalf("B2 = %q, want the numeric cell 1", raw)
	}
}
