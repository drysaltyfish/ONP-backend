package io_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/xuri/excelize/v2"
)

// addField creates one extra field of a materialized table. A lookup carries
// the ids of the relation field it resolves through, so it can only be
// declared once the table exists.
func (h *harness) addField(tableID string, in data.FieldInput) data.Field {
	h.t.Helper()
	field, err := h.stack.Runtime.Data.CreateField(h.ctx(), tableID, in)
	if err != nil {
		h.t.Fatalf("create field %q: %v", in.Name, err)
	}
	return field
}

// storedData returns the stored cells of the one record of tableID, keyed by
// field id. The import half of a round trip is asserted on the stored form: the
// read path would show the value it derived, not the value the file wrote.
func (h *harness) storedData(tableID string) map[string]any {
	h.t.Helper()
	var raw []byte
	if err := h.stack.Pool.QueryRow(context.Background(),
		"SELECT data FROM records WHERE table_id=$1 AND deleted_at IS NULL",
		tableID).Scan(&raw); err != nil {
		h.t.Fatalf("load the stored record of %s: %v", tableID, err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		h.t.Fatalf("decode the stored record (%s): %v", raw, err)
	}
	return out
}

// sameCellValues reports whether one multi-value cell names exactly want. The
// stored order of a relation set is the target id order, which a test cannot
// predict from the ids it was handed, so the comparison is a set.
func sameCellValues(got string, want []string) bool {
	parts := strings.Split(got, ",")
	if len(parts) != len(want) {
		return false
	}
	wanted := append([]string(nil), want...)
	sort.Strings(parts)
	sort.Strings(wanted)
	for index := range parts {
		if parts[index] != wanted[index] {
			return false
		}
	}
	return true
}

// sameJSONValues is the JSON counterpart of sameCellValues.
func sameJSONValues(got any, want []string) bool {
	list, ok := got.([]any)
	if !ok || len(list) != len(want) {
		return false
	}
	parts := make([]string, 0, len(list))
	for _, item := range list {
		text, ok := item.(string)
		if !ok {
			return false
		}
		parts = append(parts, text)
	}
	return sameCellValues(strings.Join(parts, ","), want)
}

// TestExportWritesLinkAndLookupCellsInTheirWireForm is the P1 of the review: a
// multi-value relation and a lookup cell leave the service as the target
// record ids (or the target field values) in all three formats, never as Go
// struct text and never as the {id,label,dangling} summary object.
func TestExportWritesLinkAndLookupCellsInTheirWireForm(t *testing.T) {
	h := newHarness(t)
	app := h.tenant.App()

	target := app.Table(testutil.FieldSpec{
		Name: "金额", Type: fieldtype.Number, Property: map[string]any{"precision": 2},
	})
	targetFields := h.fields(target.TableID())
	first := target.Record(map[string]any{"标题": "甲", "金额": "10"})
	second := target.Record(map[string]any{"标题": "乙", "金额": "20.5"})

	source := app.Table(
		testutil.FieldSpec{Name: "关联", Type: fieldtype.DuplexLink,
			Property: map[string]any{link.PropertyTargetTableID: target.TableID()}},
		testutil.FieldSpec{Name: "客户", Type: fieldtype.Link,
			Property: map[string]any{link.PropertyTargetTableID: target.TableID()}},
		testutil.FieldSpec{Name: "日期", Type: fieldtype.Date,
			Property: map[string]any{"format": "date"}},
		testutil.FieldSpec{Name: "大整数", Type: fieldtype.Number},
		testutil.FieldSpec{Name: "公式", Type: fieldtype.Text},
	)
	tableID := source.TableID()
	fields := h.fields(tableID)
	clientTitle := h.addField(tableID, data.FieldInput{
		Name: "客户标题", Type: fieldtype.Lookup,
		Property: map[string]any{
			link.PropertyLinkFieldID:   fields["客户"].ID,
			link.PropertyTargetFieldID: targetFields["标题"].ID,
		},
	})
	relationTitle := h.addField(tableID, data.FieldInput{
		Name: "关联标题", Type: fieldtype.Lookup,
		Property: map[string]any{
			link.PropertyLinkFieldID:   fields["关联"].ID,
			link.PropertyTargetFieldID: targetFields["标题"].ID,
		},
	})
	source.Record(map[string]any{
		"标题": "源", "关联": []any{second.RecordID, first.RecordID},
		"客户": first.RecordID, "日期": "2026-01-02",
		"大整数": "9007199254740993", "公式": "=SUM(A1:B1)",
	})
	wantIDs := []string{first.RecordID, second.RecordID}
	sort.Strings(wantIDs)
	wantLabels := []string{"甲", "乙"}

	// CSV: the header is the field names, so the wire form of every cell is
	// what a person reads in the file.
	csvExport := h.wait(h.submit(tableID, map[string]any{"format": "csv"}).ID)
	if csvExport.Status != "succeeded" {
		t.Fatalf("csv export status = %s error=%+v, want succeeded", csvExport.Status, csvExport.Error)
	}
	rows := h.downloadCSV(csvExport)
	if len(rows) != 2 {
		t.Fatalf("csv has %d rows, want header + one record: %v", len(rows), rows)
	}
	header, csvRow := rows[0], rows[1]
	cell := func(name string) string { return csvRow[columnIndex(t, header, name)] }
	if got := cell("关联"); got != strings.Join(wantIDs, ",") {
		t.Errorf("csv 关联 = %q, want the target ids %q", got, strings.Join(wantIDs, ","))
	}
	if got := cell("客户标题"); got != "甲" {
		t.Errorf("csv 客户标题 = %q, want the looked-up value 甲", got)
	}
	if got := cell("关联标题"); !sameCellValues(got, wantLabels) {
		t.Errorf("csv 关联标题 = %q, want the looked-up values %v", got, wantLabels)
	}
	if got := cell("日期"); got != "2026-01-02" {
		t.Errorf("csv 日期 = %q, want the stored date", got)
	}
	if got := cell("大整数"); got != "9007199254740993" {
		t.Errorf("csv 大整数 = %q, want every digit", got)
	}
	if got := cell("公式"); got != "'=SUM(A1:B1)" {
		t.Errorf("csv 公式 = %q, want the neutralised cell", got)
	}

	// JSON: keys are field ids, a multi-value cell is an array and a text cell
	// is the stored text (no spreadsheet evaluates a JSON value).
	jsonExport := h.wait(h.submit(tableID, map[string]any{"format": "json"}).ID)
	if jsonExport.Status != "succeeded" {
		t.Fatalf("json export status = %s error=%+v, want succeeded", jsonExport.Status, jsonExport.Error)
	}
	items := h.downloadJSON(jsonExport)
	if len(items) != 1 {
		t.Fatalf("json export has %d records, want 1: %v", len(items), items)
	}
	item := items[0]
	if got := item[fields["关联"].ID]; !sameJSONValues(got, wantIDs) {
		t.Errorf("json 关联 = %#v, want the target ids %v", got, wantIDs)
	}
	if got := item[clientTitle.ID]; got != "甲" {
		t.Errorf("json 客户标题 = %#v, want the looked-up value 甲", got)
	}
	if got := item[relationTitle.ID]; !sameJSONValues(got, wantLabels) {
		t.Errorf("json 关联标题 = %#v, want the looked-up values %v", got, wantLabels)
	}
	if got := item[fields["公式"].ID]; got != "=SUM(A1:B1)" {
		t.Errorf("json 公式 = %#v, want the stored text", got)
	}
	if got := item[fields["日期"].ID]; got != "2026-01-02" {
		t.Errorf("json 日期 = %#v, want the stored date", got)
	}
	if got := item[fields["大整数"].ID]; got != "9007199254740993" {
		t.Errorf("json 大整数 = %#v, want the canonical decimal as a string", got)
	}

	// xlsx: a numeric and a date cell are native, every other cell is the
	// same string the CSV carries.
	xlsxExport := h.wait(h.submit(tableID, map[string]any{"format": "xlsx"}).ID)
	if xlsxExport.Status != "succeeded" {
		t.Fatalf("xlsx export status = %s error=%+v, want succeeded", xlsxExport.Status, xlsxExport.Error)
	}
	code, body := h.download(xlsxExport.DownloadURL)
	if code != http.StatusOK {
		t.Fatalf("download the workbook = %d %s", code, body)
	}
	book, err := excelize.OpenReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("open the exported workbook: %v", err)
	}
	defer book.Close()
	sheet := book.GetSheetList()[0]
	all, err := book.GetRows(sheet)
	if err != nil {
		t.Fatalf("read the worksheet: %v", err)
	}
	xlsxHeader := all[0]
	rawCell := func(name string) string {
		column := columnIndex(t, xlsxHeader, name) + 1
		value, err := book.GetCellValue(sheet, xlsxAxis(t, column, 2), excelize.Options{RawCellValue: true})
		if err != nil {
			t.Fatalf("read cell %q: %v", name, err)
		}
		return value
	}
	if got := rawCell("关联"); got != strings.Join(wantIDs, ",") {
		t.Errorf("xlsx 关联 = %q, want the target ids %q", got, strings.Join(wantIDs, ","))
	}
	if got := rawCell("客户标题"); got != "甲" {
		t.Errorf("xlsx 客户标题 = %q, want the looked-up value 甲", got)
	}
	if got := rawCell("关联标题"); !sameCellValues(got, wantLabels) {
		t.Errorf("xlsx 关联标题 = %q, want the looked-up values %v", got, wantLabels)
	}
	if got := rawCell("大整数"); got != "9007199254740993" {
		t.Errorf("xlsx 大整数 = %q, want every digit", got)
	}
	if got := rawCell("公式"); got != "=SUM(A1:B1)" {
		t.Errorf("xlsx 公式 = %q, want the stored text (a string cell is not a formula)", got)
	}
	formatted, err := book.GetCellValue(sheet, xlsxAxis(t, columnIndex(t, xlsxHeader, "日期")+1, 2))
	if err != nil {
		t.Fatalf("read the date cell: %v", err)
	}
	if formatted != "2026-01-02" {
		t.Errorf("xlsx 日期 = %q, want the formatted date", formatted)
	}
}

// TestExportedCsvImportsBackWithoutTheNeutralisedPrefix is the round trip the
// documentation promises: the file an export produces is a file the import
// accepts, and the neutralising prefix the export adds is removed again on the
// way back in - the stored value is not polluted by it.
func TestExportedCsvImportsBackWithoutTheNeutralisedPrefix(t *testing.T) {
	h := newHarness(t)
	app := h.tenant.App()
	table := func() *testutil.TableRef {
		return app.Table(
			testutil.FieldSpec{Name: "公式", Type: fieldtype.Text},
			testutil.FieldSpec{Name: "日期", Type: fieldtype.Date,
				Property: map[string]any{"format": "date"}},
			testutil.FieldSpec{Name: "大整数", Type: fieldtype.Number},
		)
	}
	source := table()
	source.Record(map[string]any{
		"标题": "甲", "公式": "=SUM(A1:B1)", "日期": "2026-01-02",
		"大整数": "9007199254740993",
	})
	exported := h.wait(h.submit(source.TableID(), map[string]any{"format": "csv"}).ID)
	if exported.Status != "succeeded" {
		t.Fatalf("export status = %s error=%+v, want succeeded", exported.Status, exported.Error)
	}
	code, body := h.download(exported.DownloadURL)
	if code != http.StatusOK {
		t.Fatalf("download = %d %s", code, body)
	}
	if !strings.Contains(string(body), "'=SUM(A1:B1)") {
		t.Fatalf("the exported csv does not neutralise the formula cell: %s", body)
	}

	destination := table()
	destinationID := destination.TableID()
	job := jobOf(t, h.post(destinationID, h.tenant.UserID, uploadRequest{file: string(body)}))
	h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)

	stored := h.storedData(destinationID)
	fields := h.fields(destinationID)
	if got := stored[fields["公式"].ID]; got != "=SUM(A1:B1)" {
		t.Errorf("imported 公式 = %#v, want the stored text =SUM(A1:B1) without the prefix", got)
	}
	if got := stored[fields["日期"].ID]; got != "2026-01-02" {
		t.Errorf("imported 日期 = %#v, want the round-tripped date", got)
	}
	if got := stored[fields["大整数"].ID]; got != "9007199254740993" {
		t.Errorf("imported 大整数 = %#v, want every digit", got)
	}
}

// TestDuplicateHeaderIsAWarningInTheDryRunReport is the last item of the
// ticket: a header the file repeats is no longer silently dropped in favour of
// the last column. The first column keeps the field and the conflict is
// reported, without turning the file into an error.
func TestDuplicateHeaderIsAWarningInTheDryRunReport(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	file := csvOf("名称,名称,数量", "a,dropped,1", "b,dropped,2")

	job := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file, dryRun: true}))
	done := h.waitStatus(job.ID, h.tenant.UserID, jobs.StatusSucceeded)
	if done.Result["error_count"] != float64(0) {
		t.Fatalf("error_count = %v, want 0: a duplicate header is a warning", done.Result["error_count"])
	}
	if done.Result["valid"] != float64(2) {
		t.Fatalf("valid = %v, want both rows: %v", done.Result["valid"], done.Result)
	}

	report := h.artifact(done, h.tenant.UserID)
	parsed, err := csv.NewReader(strings.NewReader(report)).ReadAll()
	if err != nil {
		t.Fatalf("parse the dry-run report: %v (%s)", err, report)
	}
	if len(parsed) != 2 {
		t.Fatalf("report = %v, want the header and one warning line", parsed)
	}
	warning := parsed[1]
	if warning[0] != "0" || warning[1] != "名称" {
		t.Fatalf("warning row = %v, want row 0 and the repeated header 名称", warning)
	}
	if warning[2] != "warning.duplicate_header" {
		t.Fatalf("warning code = %q, want warning.duplicate_header", warning[2])
	}

	// The confirmed import of the same file keeps the first column and maps
	// the cells after it to their own fields.
	confirm := jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: file}))
	h.waitStatus(confirm.ID, h.tenant.UserID, jobs.StatusSucceeded)
	fields := h.fields(h.tableID())
	var names, quantities []string
	rows, err := h.stack.Pool.Query(context.Background(),
		"SELECT data->>$1, data->>$2 FROM records WHERE table_id=$3 AND deleted_at IS NULL ORDER BY data->>$1",
		fields["名称"].ID, fields["数量"].ID, tableID)
	if err != nil {
		t.Fatalf("read the imported rows: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, quantity string
		if err := rows.Scan(&name, &quantity); err != nil {
			t.Fatalf("scan the imported row: %v", err)
		}
		names = append(names, name)
		quantities = append(quantities, quantity)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the imported rows: %v", err)
	}
	if strings.Join(names, ",") != "a,b" {
		t.Fatalf("imported 名称 = %v, want the first column of both rows", names)
	}
	if strings.Join(quantities, ",") != "1,2" {
		t.Fatalf("imported 数量 = %v, want the cells after the repeated header", quantities)
	}
}
