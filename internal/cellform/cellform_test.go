package cellform_test

import (
	"reflect"
	"testing"

	"github.com/bitnp/onp-backend/internal/cellform"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
)

// formats are the three wire formats of one cell. The round trip must hold in
// every one of them, which is what makes "the exported file can be imported
// back" an assertable property instead of a hope.
var formats = []struct {
	name   string
	format cellform.Format
}{
	{"csv", cellform.FormatCSV},
	{"json", cellform.FormatJSON},
	{"xlsx", cellform.FormatXLSX},
}

// TestFromWireInvertsToWireInEveryFormat is the property the module exists for:
// every stored value survives its own wire form, in every format. The six cases
// are the six kinds of cell the ticket names: a multi-value relation, a single
// and a multi-value lookup, a formula-neutralised text, a date and a big
// integer.
func TestFromWireInvertsToWireInEveryFormat(t *testing.T) {
	duplex := data.Field{ID: "f-duplex", Name: "关联", Type: fieldtype.DuplexLink}
	singleLink := data.Field{ID: "f-link", Name: "客户", Type: fieldtype.Link}
	lookup := data.Field{ID: "f-lookup", Name: "关联标题", Type: fieldtype.Lookup}
	text := data.Field{ID: "f-text", Name: "公式", Type: fieldtype.Text}
	date := data.Field{ID: "f-date", Name: "日期", Type: fieldtype.Date,
		Property: map[string]any{"format": "date"}}
	number := data.Field{ID: "f-number", Name: "大整数", Type: fieldtype.Number}

	cases := []struct {
		name  string
		field data.Field
		value any
	}{
		{"multi value relation", duplex, []any{"01HXA", "01HXB"}},
		{"single value relation", singleLink, "01HXA"},
		{"single value lookup", lookup, "甲"},
		{"multi value lookup", lookup, []any{"甲", "乙"}},
		{"formula neutralised text", text, "=SUM(A1:B1)"},
		{"date", date, "2026-01-02"},
		{"big integer", number, "9007199254740993"},
	}
	for _, format := range formats {
		for _, c := range cases {
			t.Run(format.name+"/"+c.name, func(t *testing.T) {
				wire, err := cellform.ToWire(c.field, c.value, format.format)
				if err != nil {
					t.Fatalf("ToWire(%#v) = %v", c.value, err)
				}
				back, err := cellform.FromWire(c.field, wire, format.format)
				if err != nil {
					t.Fatalf("FromWire(%#v) = %v", wire, err)
				}
				if !reflect.DeepEqual(back, c.value) {
					t.Fatalf("FromWire(ToWire(%#v)) = %#v, want the original value", c.value, back)
				}
			})
		}
	}
}

// TestToWireKeepsOnlyTheWireFormOfAReadDerivedCell is the P1 of the review: the
// read pipeline writes link summaries and lookup values into the record, and
// the wire form of those cells is the target id or the target field value -
// never a Go struct and never an object the specification forbids.
func TestToWireKeepsOnlyTheWireFormOfAReadDerivedCell(t *testing.T) {
	label := "甲"
	singleLink := data.Field{ID: "f-link", Name: "客户", Type: fieldtype.Link}
	duplex := data.Field{ID: "f-duplex", Name: "关联", Type: fieldtype.DuplexLink}
	lookup := data.Field{ID: "f-lookup", Name: "关联标题", Type: fieldtype.Lookup}
	value := "甲"

	cases := []struct {
		name   string
		field  data.Field
		stored any
		format cellform.Format
		want   any
	}{
		{"link summary becomes the target id", singleLink,
			link.Summary{ID: "01HXA", Label: &label}, cellform.FormatCSV, "01HXA"},
		{"link summary in json", singleLink,
			link.Summary{ID: "01HXA", Dangling: true}, cellform.FormatJSON, "01HXA"},
		{"duplex summaries become the target ids", duplex,
			[]link.Summary{{ID: "01HXA"}, {ID: "01HXB"}}, cellform.FormatCSV, "01HXA,01HXB"},
		{"duplex summaries in json", duplex,
			[]link.Summary{{ID: "01HXA"}, {ID: "01HXB"}}, cellform.FormatJSON, []any{"01HXA", "01HXB"}},
		{"lookup value becomes the target field value", lookup,
			link.LookupValue{ID: "01HXA", Value: "甲"}, cellform.FormatCSV, "甲"},
		{"lookup values in json", lookup,
			[]link.LookupValue{{ID: "01HXA", Value: value}, {ID: "01HXB", Value: "乙"}},
			cellform.FormatJSON, []any{"甲", "乙"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := cellform.ToWire(c.field, c.stored, c.format)
			if err != nil {
				t.Fatalf("ToWire(%#v) = %v", c.stored, err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("ToWire(%#v) = %#v, want %#v", c.stored, got, c.want)
			}
		})
	}
}

// TestToWireNeutralisesOnlyTheFormatsThatNeedIt pins the two halves of the
// formula rule: a CSV cell is text a spreadsheet evaluates, so it is prefixed;
// a JSON value and an xlsx string cell are not formulas, so they are not.
func TestToWireNeutralisesOnlyTheFormatsThatNeedIt(t *testing.T) {
	text := data.Field{ID: "f-text", Name: "备注", Type: fieldtype.Text}
	number := data.Field{ID: "f-number", Name: "数量", Type: fieldtype.Number}

	if got, err := cellform.ToWire(text, "=SUM(A1)", cellform.FormatCSV); err != nil || got != "'=SUM(A1)" {
		t.Fatalf("csv text = %#v (err %v), want the neutralised cell", got, err)
	}
	if got, err := cellform.ToWire(text, "=SUM(A1)", cellform.FormatJSON); err != nil || got != "=SUM(A1)" {
		t.Fatalf("json text = %#v (err %v), want the stored text", got, err)
	}
	if got, err := cellform.ToWire(text, "=SUM(A1)", cellform.FormatXLSX); err != nil || got != "=SUM(A1)" {
		t.Fatalf("xlsx text = %#v (err %v), want the stored text", got, err)
	}
	// A number cell legitimately starts with a sign: neutralising it would
	// corrupt the value.
	if got, err := cellform.ToWire(number, "-12.5", cellform.FormatCSV); err != nil || got != "-12.5" {
		t.Fatalf("csv number = %#v (err %v), want the sign kept", got, err)
	}
}
