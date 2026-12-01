package io

import (
	"context"
	"errors"
	stdio "io"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
	"github.com/bitnp/onp-backend/internal/records"
)

// fakePager yields explicit pages, so the reader can be driven without a
// database: the export pipeline's behaviour (framing, progress, cancellation)
// is a pure function of the pages it is given.
type fakePager struct {
	pages  [][]records.Record
	total  int
	err    error
	failAt int
	calls  int
}

func (p *fakePager) page(_ context.Context, offset *int, _ string, _ int) (pageResult, error) {
	if p.err != nil && p.calls == p.failAt {
		p.calls++
		return pageResult{}, p.err
	}
	p.calls++
	if len(p.pages) == 0 {
		return pageResult{}, nil
	}
	rows := p.pages[0]
	p.pages = p.pages[1:]
	out := pageResult{rows: rows}
	if len(p.pages) > 0 {
		out.next = "cursor"
	}
	if offset != nil && p.total > 0 {
		total := p.total
		out.total = &total
	}
	return out, nil
}

// exportColumnsFixture is the column list the framing tests export.
func exportColumnsFixture() []data.Field {
	return []data.Field{
		{ID: "f-title", Name: "名称", Type: fieldtype.Text},
		{ID: "f-amount", Name: "数量", Type: fieldtype.Number},
	}
}

// exportRecord builds one record of the fixture columns.
func exportRecord(title, amount string) records.Record {
	return records.Record{ID: "r-" + title, Data: map[string]any{
		"f-title": title, "f-amount": amount,
	}}
}

// readExport drains one reader.
func readExport(t *testing.T, source resolved, batch int, report progressFunc) string {
	t.Helper()
	reader := newExportReader(context.Background(), source, batch, report)
	raw, err := stdio.ReadAll(reader)
	if err != nil {
		t.Fatalf("read export: %v", err)
	}
	return string(raw)
}

// TestExportReaderFramesCsv locks the CSV framing: one header of field names,
// one row per record, stored values unchanged.
func TestExportReaderFramesCsv(t *testing.T) {
	source := resolved{format: FormatCSV, columns: exportColumnsFixture(), pager: &fakePager{
		pages: [][]records.Record{{exportRecord("甲", "1"), exportRecord("乙", "2")}},
	}}
	got := readExport(t, source, 2, nil)
	want := "名称,数量\n甲,1\n乙,2\n"
	if got != want {
		t.Fatalf("csv = %q, want %q", got, want)
	}
}

// TestExportReaderFramesJson locks the JSON framing: one array whose objects are
// keyed by field id, with a null for a column the record does not carry.
func TestExportReaderFramesJson(t *testing.T) {
	sparse := records.Record{ID: "r-丙", Data: map[string]any{"f-title": "丙"}}
	source := resolved{format: FormatJSON, columns: exportColumnsFixture(), pager: &fakePager{
		pages: [][]records.Record{{exportRecord("甲", "1"), sparse}},
	}}
	got := readExport(t, source, 2, nil)
	want := "[\n{\"f-amount\":\"1\",\"f-title\":\"甲\"},\n{\"f-amount\":null,\"f-title\":\"丙\"}\n]\n"
	if got != want {
		t.Fatalf("json = %q, want %q", got, want)
	}
}

// TestExportReaderReportsProgressByWrittenRows is the progress rule: the share
// is written/total, it never reaches 100 before the job framework says so, and
// a source without a total reports nothing.
func TestExportReaderReportsProgressByWrittenRows(t *testing.T) {
	var shares []int
	report := func(percent int, phase string) error {
		if phase != "exporting" {
			t.Fatalf("phase = %q, want exporting", phase)
		}
		shares = append(shares, percent)
		return nil
	}
	page := make([]records.Record, 0, progressEvery)
	for index := 0; index < progressEvery*3; index++ {
		page = append(page, exportRecord("row", "1"))
	}
	source := resolved{format: FormatCSV, columns: exportColumnsFixture(), pager: &fakePager{
		pages: [][]records.Record{page}, total: progressEvery * 6,
	}}
	reader := newExportReader(context.Background(), source, progressEvery, report)
	if _, err := stdio.ReadAll(reader); err != nil {
		t.Fatalf("read export: %v", err)
	}
	if reader.Rows() != int64(progressEvery*3) {
		t.Fatalf("rows = %d, want %d", reader.Rows(), progressEvery*3)
	}
	want := []int{16, 33, 50}
	if len(shares) != len(want) {
		t.Fatalf("progress shares = %v, want %v", shares, want)
	}
	for index := range want {
		if shares[index] != want[index] {
			t.Fatalf("progress shares = %v, want %v", shares, want)
		}
	}

	// A source that reports no total has no share to compute: it must not
	// invent one.
	var withoutTotal []int
	source.pager = &fakePager{pages: [][]records.Record{page}}
	quiet := newExportReader(context.Background(), source, progressEvery, func(percent int, phase string) error {
		withoutTotal = append(withoutTotal, percent)
		return nil
	})
	if _, err := stdio.ReadAll(quiet); err != nil {
		t.Fatalf("read export: %v", err)
	}
	if len(withoutTotal) != 0 {
		t.Fatalf("progress = %v, want no updates without a total", withoutTotal)
	}
}

// TestExportReaderStopsAtTheFirstPageFailure keeps a read failure from being
// swallowed: the reader returns the underlying error, which is what the job
// framework records as the task failure.
func TestExportReaderStopsAtTheFirstPageFailure(t *testing.T) {
	boom := errors.New("query failed")
	source := resolved{format: FormatCSV, columns: exportColumnsFixture(), pager: &fakePager{
		pages: [][]records.Record{{exportRecord("甲", "1")}, {exportRecord("乙", "2")}},
		err:   boom, failAt: 1,
	}}
	reader := newExportReader(context.Background(), source, 1, nil)
	raw, err := stdio.ReadAll(reader)
	if !errors.Is(err, boom) {
		t.Fatalf("read error = %v, want %v", err, boom)
	}
	if !strings.HasPrefix(string(raw), "名称,数量\n甲,1\n") {
		t.Fatalf("rows written before the failure = %q", raw)
	}
}

// TestCsvCellRendersStoredValues covers the cell rendering rules: option and
// link values stay ids, numbers stay canonical text, and only a text cell that
// starts a formula is neutralised.
func TestCsvCellRendersStoredValues(t *testing.T) {
	text := data.Field{ID: "f", Name: "文本", Type: fieldtype.Text}
	number := data.Field{ID: "n", Name: "数字", Type: fieldtype.Number}
	linked := data.Field{ID: "l", Name: "关联", Type: fieldtype.Link}
	cases := []struct {
		name  string
		field data.Field
		value any
		want  string
	}{
		{"missing", text, nil, ""},
		{"text", text, "普通", "普通"},
		{"formula", text, "=SUM(A1)", "'=SUM(A1)"},
		{"negative number", number, "-12.5", "-12.5"},
		{"bool", data.Field{ID: "b", Name: "勾选", Type: fieldtype.Checkbox}, true, "true"},
		{"link", linked, link.Summary{ID: "01HXRECORD"}, "01HXRECORD"},
		{"multi value", data.Field{ID: "m", Name: "多选", Type: fieldtype.MultiSelect}, []any{"a", "b"}, "a,b"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := csvCell(c.field, c.value); got != c.want {
				t.Fatalf("csvCell = %q, want %q", got, c.want)
			}
		})
	}
}

// TestExportValueKeepsStoredForms is the JSON counterpart: a link cell leaves the
// service as the stored target id, never as the read summary.
func TestExportValueKeepsStoredForms(t *testing.T) {
	value := exportValue(link.Summary{ID: "01HXTARGET", Dangling: true})
	if value != "01HXTARGET" {
		t.Fatalf("exportValue(link) = %#v, want the stored id", value)
	}
	list := exportValue([]any{link.Summary{ID: "a"}, link.Summary{ID: "b"}})
	items, ok := list.([]any)
	if !ok || len(items) != 2 || items[0] != "a" || items[1] != "b" {
		t.Fatalf("exportValue(list) = %#v, want the stored ids", list)
	}
}
