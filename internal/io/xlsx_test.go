package io_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/xuri/excelize/v2"
)

// --- fixtures (ticket 16) ---

// xlsxBook builds one workbook fixture of the import cases.
type xlsxBook struct {
	t    *testing.T
	book *excelize.File
}

// newXlsxBook starts a workbook whose single worksheet carries the given name.
func newXlsxBook(t *testing.T, sheet string) *xlsxBook {
	t.Helper()
	book := excelize.NewFile()
	if err := book.SetSheetName(book.GetSheetName(0), sheet); err != nil {
		t.Fatalf("rename the default sheet: %v", err)
	}
	return &xlsxBook{t: t, book: book}
}

// addSheet adds one more worksheet.
func (b *xlsxBook) addSheet(name string) {
	b.t.Helper()
	if _, err := b.book.NewSheet(name); err != nil {
		b.t.Fatalf("add sheet %q: %v", name, err)
	}
}

// set writes one cell of the fixture.
func (b *xlsxBook) set(sheet, cell string, value any) {
	b.t.Helper()
	if err := b.book.SetCellValue(sheet, cell, value); err != nil {
		b.t.Fatalf("set %s!%s: %v", sheet, cell, err)
	}
}

// bytes renders the workbook as an upload body.
func (b *xlsxBook) bytes() []byte {
	b.t.Helper()
	var buf bytes.Buffer
	if err := b.book.Write(&buf); err != nil {
		b.t.Fatalf("render the workbook: %v", err)
	}
	return buf.Bytes()
}

// postFile uploads one binary file with the given multipart fields. The CSV
// helper of ticket 14 takes a string; a workbook is not a string.
func (h *harness) postFile(tableID, userID, filename string, file []byte, fields map[string]string) *http.Response {
	h.t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		h.t.Fatalf("create file part: %v", err)
	}
	if _, err := part.Write(file); err != nil {
		h.t.Fatalf("write file part: %v", err)
	}
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			h.t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := writer.Close(); err != nil {
		h.t.Fatalf("close multipart writer: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, h.stack.Server.URL+"/v1/tables/"+tableID+"/imports", &body)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	h.auth(req, userID)
	res, err := h.stack.Client().Do(req)
	if err != nil {
		h.t.Fatalf("post import: %v", err)
	}
	return res
}

// recordData returns the stored data of every active record of one table.
func (h *harness) recordData(tableID string) []map[string]any {
	h.t.Helper()
	rows, err := h.stack.Pool.Query(context.Background(),
		"SELECT data FROM records WHERE table_id=$1 AND deleted_at IS NULL ORDER BY id", tableID)
	if err != nil {
		h.t.Fatalf("query records: %v", err)
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			h.t.Fatalf("scan record: %v", err)
		}
		var data map[string]any
		if err := json.Unmarshal(raw, &data); err != nil {
			h.t.Fatalf("decode record data: %v", err)
		}
		out = append(out, data)
	}
	return out
}

// --- import ---

// TestImportXlsxWritesNativeNumberAndDateValues is the type contract of the
// import: a number cell becomes the canonical decimal of the field, a date cell
// becomes the stored date, and a text cell such as 00123 keeps its leading
// zeros instead of being read as a number.
func TestImportXlsxWritesNativeNumberAndDateValues(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table(
		testutil.FieldSpec{Name: "数量", Type: fieldtype.Number, Property: map[string]any{"precision": 2}},
		testutil.FieldSpec{Name: "日期", Type: fieldtype.Date, Property: map[string]any{"format": "date"}},
		testutil.FieldSpec{Name: "备注", Type: fieldtype.Text},
	)
	tableID := table.TableID()
	fields := h.fields(tableID)
	book := newXlsxBook(t, "数据")
	book.set("数据", "A1", "标题")
	book.set("数据", "B1", "数量")
	book.set("数据", "C1", "日期")
	book.set("数据", "D1", "备注")
	book.set("数据", "A2", "甲")
	book.set("数据", "B2", 12.5)
	book.set("数据", "C2", time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))
	book.set("数据", "D2", "00123")

	res := h.postFile(tableID, h.tenant.UserID, "data.xlsx", book.bytes(), map[string]string{"format": "xlsx"})
	job := jobOf(t, res)
	h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)

	records := h.recordData(tableID)
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	data := records[0]
	if got := data[fields["数量"].ID]; got != "12.5" {
		t.Errorf("数量 = %v, want the canonical decimal 12.5", got)
	}
	if got := data[fields["日期"].ID]; got != "2024-01-02" {
		t.Errorf("日期 = %v, want 2024-01-02", got)
	}
	if got := data[fields["备注"].ID]; got != "00123" {
		t.Errorf("备注 = %v, want the text 00123", got)
	}
}

// TestImportXlsxNeedsTheSheetWhenTheWorkbookHasSeveral locks the worksheet rule
// end to end: an ambiguous workbook is refused before a job exists, a named one
// imports exactly that worksheet, and an unknown name is a 422 with the
// available names.
func TestImportXlsxNeedsTheSheetWhenTheWorkbookHasSeveral(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	book := newXlsxBook(t, "数据一")
	book.set("数据一", "A1", "名称")
	book.set("数据一", "A2", "一")
	book.addSheet("数据二")
	book.set("数据二", "A1", "名称")
	book.set("数据二", "A2", "二")
	body := book.bytes()

	res := h.postFile(tableID, h.tenant.UserID, "data.xlsx", body, map[string]string{"format": "xlsx"})
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", res.StatusCode, readAll(t, res))
	}
	err := decodeError(t, res)
	if err.Error.Code != "validation.sheet_required" {
		t.Fatalf("code = %q, want validation.sheet_required", err.Error.Code)
	}
	sheets, _ := err.Error.Details["sheets"].([]any)
	if len(sheets) != 2 {
		t.Fatalf("details.sheets = %v, want both worksheet names", err.Error.Details)
	}
	if got := h.countJobs(); got != 0 {
		t.Fatalf("the refused upload created %d jobs, want 0", got)
	}

	res = h.postFile(tableID, h.tenant.UserID, "data.xlsx", body,
		map[string]string{"format": "xlsx", "sheet": "不存在"})
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (body %s)", res.StatusCode, readAll(t, res))
	}
	if code := decodeError(t, res).Error.Code; code != "validation.invalid" {
		t.Fatalf("code = %q, want validation.invalid", code)
	}
	if got := h.countJobs(); got != 0 {
		t.Fatalf("the refused upload created %d jobs, want 0", got)
	}

	res = h.postFile(tableID, h.tenant.UserID, "data.xlsx", body,
		map[string]string{"format": "xlsx", "sheet": "数据二"})
	job := jobOf(t, res)
	h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	records := h.recordData(tableID)
	if len(records) != 1 {
		t.Fatalf("records = %d, want the single row of the chosen sheet", len(records))
	}
	if got := records[0][h.fields(tableID)["名称"].ID]; got != "二" {
		t.Fatalf("名称 = %v, want the row of 数据二", got)
	}
}

// TestImportXlsxDryRunReportsTheFailingRowAndWritesNothing keeps the dry run
// shared with CSV: the same report shape, the same row and column, and no
// business write.
func TestImportXlsxDryRunReportsTheFailingRowAndWritesNothing(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	book := newXlsxBook(t, "数据")
	book.set("数据", "A1", "名称")
	book.set("数据", "B1", "数量")
	book.set("数据", "A2", "ok")
	book.set("数据", "B2", 1)
	book.set("数据", "A3", "bad")
	book.set("数据", "B3", "not-a-number")

	res := h.postFile(tableID, h.tenant.UserID, "data.xlsx", book.bytes(),
		map[string]string{"format": "xlsx", "dry_run": "true"})
	job := jobOf(t, res)
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	if got := h.countRecords(); got != 0 {
		t.Fatalf("the dry run wrote %d records, want 0", got)
	}
	if done.Result["rows"] != float64(2) {
		t.Fatalf("rows = %v, want 2 (result %v)", done.Result["rows"], done.Result)
	}
	report := parseReport(t, h.artifact(done, h.tenant.UserID))
	if len(report) != 1 {
		t.Fatalf("report = %v, want exactly one rejected row", report)
	}
	if report[0]["row"] != "2" || report[0]["column"] != "数量" {
		t.Fatalf("entry = %v, want row 2 column 数量", report[0])
	}
	if report[0]["code"] != "validation.invalid" {
		t.Fatalf("code = %q, want validation.invalid", report[0]["code"])
	}
}

// TestImportXlsxFailureRollsBackTheWholeImport is the transaction rule: one
// rejected row leaves no record and no operation behind.
func TestImportXlsxFailureRollsBackTheWholeImport(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	book := newXlsxBook(t, "数据")
	book.set("数据", "A1", "名称")
	book.set("数据", "B1", "数量")
	book.set("数据", "A2", "ok")
	book.set("数据", "B2", 1)
	book.set("数据", "B3", 2)

	res := h.postFile(tableID, h.tenant.UserID, "data.xlsx", book.bytes(), map[string]string{"format": "xlsx"})
	job := jobOf(t, res)
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusFailed)
	if done.Error == nil {
		t.Fatal("the failed import reports no error")
	}
	if got := h.countRecords(); got != 0 {
		t.Fatalf("the failed import left %d records, want 0", got)
	}
	if got := h.countOperations(); got != 0 {
		t.Fatalf("the failed import left %d operations, want 0", got)
	}
}

// --- export ---

// TestExportXlsxKeepsNativeCellTypesAndColumnWidths is the format contract of
// the export: a number is a numeric cell, a date is a date cell with its own
// number format, text stays text, and the columns are wide enough to read.
func TestExportXlsxKeepsNativeCellTypesAndColumnWidths(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table(
		testutil.FieldSpec{Name: "数量", Type: fieldtype.Number, Property: map[string]any{"precision": 2}},
		testutil.FieldSpec{Name: "日期", Type: fieldtype.Date, Property: map[string]any{"format": "date"}},
		testutil.FieldSpec{Name: "备注", Type: fieldtype.Text},
		testutil.FieldSpec{Name: "已确认", Type: fieldtype.Checkbox},
	)
	table.Record(map[string]any{
		"标题": "甲", "数量": "12.5", "日期": "2024-01-02",
		"备注": "00123", "已确认": true,
	})

	job := h.submit(table.TableID(), map[string]any{"format": "xlsx"})
	finished := h.wait(job.ID)
	if finished.Status != "succeeded" {
		t.Fatalf("export status = %s error=%+v, want succeeded", finished.Status, finished.Error)
	}
	if finished.Rows != 1 {
		t.Fatalf("rows = %d, want 1", finished.Rows)
	}
	code, body := h.download(finished.DownloadURL)
	if code != http.StatusOK {
		t.Fatalf("download = %d %s", code, body)
	}
	book, err := excelize.OpenReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("open the exported workbook: %v", err)
	}
	defer book.Close()
	list := book.GetSheetList()
	if len(list) != 1 {
		t.Fatalf("sheets = %v, want one", list)
	}
	sheet := list[0]
	header, err := book.GetRows(sheet)
	if err != nil {
		t.Fatalf("read rows: %v", err)
	}
	if len(header) != 2 {
		t.Fatalf("the workbook has %d rows, want header + one record: %v", len(header), header)
	}
	column := map[string]int{}
	for index, name := range header[0] {
		column[name] = index + 1
	}

	// The header is bold, which is what tells a reader it is a header.
	styleID, err := book.GetCellStyle(sheet, "A1")
	if err != nil {
		t.Fatalf("header style: %v", err)
	}
	style, err := book.GetStyle(styleID)
	if err != nil {
		t.Fatalf("header style body: %v", err)
	}
	if style.Font == nil || !style.Font.Bold {
		t.Fatalf("the header cell is not bold: %+v", style.Font)
	}

	quantity := xlsxAxis(t, column["数量"], 2)
	if cellType, _ := book.GetCellType(sheet, quantity); cellType == excelize.CellTypeSharedString {
		t.Fatalf("数量 is a text cell, want a numeric one")
	}
	if raw, _ := book.GetCellValue(sheet, quantity, excelize.Options{RawCellValue: true}); raw != "12.5" {
		t.Fatalf("数量 raw = %q, want the numeric 12.5", raw)
	}

	date := xlsxAxis(t, column["日期"], 2)
	dateStyle, err := book.GetCellStyle(sheet, date)
	if err != nil {
		t.Fatalf("date style: %v", err)
	}
	format, err := book.GetStyle(dateStyle)
	if err != nil {
		t.Fatalf("date style body: %v", err)
	}
	if format.CustomNumFmt == nil || *format.CustomNumFmt != "yyyy-mm-dd" {
		t.Fatalf("the date cell carries no date format: %+v", format.CustomNumFmt)
	}
	if formatted, _ := book.GetCellValue(sheet, date); formatted != "2024-01-02" {
		t.Fatalf("日期 = %q, want the formatted date", formatted)
	}

	note := xlsxAxis(t, column["备注"], 2)
	if got, _ := book.GetCellValue(sheet, note, excelize.Options{RawCellValue: true}); got != "00123" {
		t.Fatalf("备注 = %q, want the text 00123", got)
	}
	if cellType, _ := book.GetCellType(sheet, note); !isTextCell(cellType) {
		t.Fatalf("备注 cell type = %v, want a text cell", cellType)
	}

	// A column width is what makes a downloaded sheet readable without
	// dragging every column open.
	width, err := book.GetColWidth(sheet, "A")
	if err != nil {
		t.Fatalf("column width: %v", err)
	}
	if width <= 0 {
		t.Fatalf("the first column has no width: %v", width)
	}
}

// isTextCell reports whether a workbook cell holds a string. The stream writer
// writes an inline string; a sheet edited in Excel usually shares them.
func isTextCell(cellType excelize.CellType) bool {
	return cellType == excelize.CellTypeInlineString || cellType == excelize.CellTypeSharedString
}

// xlsxAxis names one cell of a workbook.
func xlsxAxis(t *testing.T, col, row int) string {
	t.Helper()
	name, err := excelize.CoordinatesToCellName(col, row)
	if err != nil {
		t.Fatalf("cell name of (%d,%d): %v", col, row, err)
	}
	return name
}

// TestExportXlsxWritesFiftyThousandRowsInOneStream is the volume case of the
// ticket: a fifty thousand row workbook finishes, the artifact has the header
// plus every row, and the export reports the same count.
func TestExportXlsxWritesFiftyThousandRowsInOneStream(t *testing.T) {
	if testing.Short() {
		t.Skip("the fifty thousand row export is the volume case")
	}
	h := newHarness(t)
	tableID := h.tableID()
	h.seedRows(tableID, 50000)

	job := h.submit(tableID, map[string]any{"format": "xlsx"})
	finished := h.wait(job.ID)
	if finished.Status != "succeeded" {
		t.Fatalf("export status = %s error=%+v, want succeeded", finished.Status, finished.Error)
	}
	if finished.Rows != 50000 {
		t.Fatalf("rows = %d, want 50000", finished.Rows)
	}
	code, body := h.download(finished.DownloadURL)
	if code != http.StatusOK {
		t.Fatalf("download = %d", code)
	}
	book, err := excelize.OpenReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("open the exported workbook: %v", err)
	}
	defer book.Close()
	sheet := book.GetSheetName(0)
	iterator, err := book.Rows(sheet)
	if err != nil {
		t.Fatalf("rows: %v", err)
	}
	defer iterator.Close()
	total := 0
	for iterator.Next() {
		total++
	}
	if total != 50001 {
		t.Fatalf("the workbook has %d rows, want header + 50000 records", total)
	}

	// A late row is still there: the export streams, it does not stop at a page.
	at, err := book.GetCellValue(sheet, "A50001", excelize.Options{RawCellValue: true})
	if err != nil {
		t.Fatalf("read the last row: %v", err)
	}
	if !strings.HasPrefix(at, "row-") {
		t.Fatalf("the last row = %q, want a seeded title", at)
	}
}
