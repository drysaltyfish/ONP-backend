package views

import (
	"encoding/json"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/query"
)

func field(id string, position int) data.Field {
	return data.Field{ID: id, Position: position, Type: fieldtype.Text}
}

func width(value int) *int { return &value }

// TestApplySectionsReplacesPresentSections pins the PATCH semantics of the
// configuration: a present section replaces the stored one as a whole, an
// absent one is untouched and an explicit null clears it.
func TestApplySectionsReplacesPresentSections(t *testing.T) {
	current := Config{
		Filter:    map[string]any{"field": "a", "op": "is_not_empty"},
		Sort:      []query.SortKey{{Field: "a", Direction: "asc"}},
		Fields:    []FieldSetting{{Field: "a", Width: width(120)}},
		RowHeight: RowHeightTall,
	}
	next, err := applySections(current, map[string]json.RawMessage{
		"sort":       json.RawMessage(`[{"field":"b","direction":"desc"}]`),
		"row_height": json.RawMessage(`"medium"`),
	})
	if err != nil {
		t.Fatalf("apply sections: %v", err)
	}
	if next.Filter["op"] != "is_not_empty" {
		t.Fatalf("an absent filter section was changed: %v", next.Filter)
	}
	if len(next.Fields) != 1 || next.Fields[0].Width == nil || *next.Fields[0].Width != 120 {
		t.Fatalf("an absent field section was changed: %v", next.Fields)
	}
	if next.RowHeight != RowHeightMedium {
		t.Fatalf("row height = %q", next.RowHeight)
	}
	if len(next.Sort) != 1 || next.Sort[0].Field != "b" || next.Sort[0].Direction != "desc" {
		t.Fatalf("sort = %v", next.Sort)
	}

	cleared, err := applySections(current, map[string]json.RawMessage{
		"filter": json.RawMessage("null"),
		"fields": json.RawMessage("[]"),
	})
	if err != nil {
		t.Fatalf("clear sections: %v", err)
	}
	if cleared.Filter != nil || cleared.Fields != nil {
		t.Fatalf("explicit null/[] must clear a section: %+v", cleared)
	}
	if cleared.Sort == nil || cleared.RowHeight != RowHeightTall {
		t.Fatalf("an untouched section was cleared: %+v", cleared)
	}
}

// TestApplySectionsRefusesUnsupportedSections pins the M1 rejections: a
// non-empty group or form is refused, an empty one is accepted and dropped, and
// an unknown member is a validation failure.
func TestApplySectionsRefusesUnsupportedSections(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		wantErr bool
	}{
		{"group-empty-array", `{"group":[]}`, false},
		{"group-null", `{"group":null}`, false},
		{"group-present", `{"group":["a"]}`, true},
		{"form-empty-object", `{"form":{}}`, false},
		{"form-present", `{"form":{"enabled":true}}`, true},
		{"unknown", `{"colours":true}`, true},
	}
	for _, c := range cases {
		raw := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(c.payload), &raw); err != nil {
			t.Fatalf("%s: decode: %v", c.name, err)
		}
		_, err := applySections(Config{}, raw)
		if c.wantErr && err == nil {
			t.Fatalf("%s: expected a validation failure", c.name)
		}
		if !c.wantErr && err != nil {
			t.Fatalf("%s: unexpected error %v", c.name, err)
		}
	}
}

// TestValidateConfigNormalizes checks the defaults and the field-list rules.
func TestValidateConfigNormalizes(t *testing.T) {
	fields := []data.Field{field("a", 0), field("b", 1)}
	cfg, err := validateConfig(fields, Config{})
	if err != nil {
		t.Fatalf("empty config: %v", err)
	}
	if cfg.RowHeight != RowHeightShort {
		t.Fatalf("default row height = %q", cfg.RowHeight)
	}

	if _, err := validateConfig(fields, Config{Fields: []FieldSetting{{Field: "a"}, {Field: "a"}}}); err == nil {
		t.Fatalf("a duplicate field must be refused")
	}
	if _, err := validateConfig(fields, Config{Fields: []FieldSetting{{Field: "unknown"}}}); err == nil {
		t.Fatalf("a field outside the table must be refused")
	}
	if _, err := validateConfig(fields, Config{Fields: []FieldSetting{{Field: "a", Width: width(1)}}}); err == nil {
		t.Fatalf("a column width below the minimum must be refused")
	}
	if _, err := validateConfig(fields, Config{RowHeight: "huge"}); err == nil {
		t.Fatalf("an unsupported row height must be refused")
	}
}

// TestRewriteFieldOrderKeepsDisplaySettings pins the reorder rewrite: the list
// follows the new table order, visibility and width survive, a new field is
// appended and a deleted field is dropped.
func TestRewriteFieldOrderKeepsDisplaySettings(t *testing.T) {
	fields := []data.Field{field("a", 0), field("c", 1), field("b", 2)}
	cfg := rewriteFieldOrder(fields, Config{Fields: []FieldSetting{
		{Field: "b", Hidden: true, Width: width(200)},
		{Field: "gone", Hidden: true},
		{Field: "a"},
	}})
	got := make([]string, 0, len(cfg.Fields))
	for _, entry := range cfg.Fields {
		got = append(got, entry.Field)
	}
	if len(got) != 3 || got[0] != "a" || got[1] != "c" || got[2] != "b" {
		t.Fatalf("rewritten order = %v, want [a c b]", got)
	}
	for _, entry := range cfg.Fields {
		switch entry.Field {
		case "b":
			if !entry.Hidden || entry.Width == nil || *entry.Width != 200 {
				t.Fatalf("the display settings of b were lost: %+v", entry)
			}
		case "c":
			if entry.Hidden || entry.Width != nil {
				t.Fatalf("a new field must be appended visible: %+v", entry)
			}
		}
	}
}

// TestEffectiveReadBuildsTheMaskAndWarnings pins the read projection: hidden
// fields leave the mask, unlisted fields stay visible, deleted fields become a
// warning and a filter over a deleted field is dropped as a whole.
func TestEffectiveReadBuildsTheMaskAndWarnings(t *testing.T) {
	fields := []data.Field{field("a", 0), field("b", 1)}
	filter, sort, mask, warnings := effectiveRead(fields, Config{
		Filter:    map[string]any{"field": "gone", "op": "is_not_empty"},
		Sort:      []query.SortKey{{Field: "gone", Direction: "asc"}, {Field: "b", Direction: "desc"}},
		Fields:    []FieldSetting{{Field: "a", Hidden: true}, {Field: "gone"}},
		RowHeight: RowHeightShort,
	})
	if filter != nil {
		t.Fatalf("a filter over a deleted field must be dropped: %v", filter)
	}
	if len(sort) != 1 || sort[0].Field != "b" {
		t.Fatalf("sort = %v", sort)
	}
	if len(mask) != 1 || mask[0] != "b" {
		t.Fatalf("mask = %v, want [b]", mask)
	}
	if len(warnings) != 1 || warnings[0].Field != "gone" || warnings[0].Code != "view.field_deleted" {
		t.Fatalf("warnings = %+v", warnings)
	}
	if warnings[0].Message == "" {
		t.Fatalf("a warning must explain the degradation")
	}

	// An unlisted field stays visible; no warning without a deletion.
	_, _, mask, warnings = effectiveRead(fields, Config{Fields: []FieldSetting{{Field: "a"}}})
	if len(mask) != 2 || len(warnings) != 0 {
		t.Fatalf("mask = %v, warnings = %v", mask, warnings)
	}

	// An empty field list means every field is visible (non-nil empty slice
	// when the table has no field at all).
	_, _, empty, _ := effectiveRead(nil, Config{})
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty project = %v", empty)
	}
}

// TestVisibleTo pins the personal visibility rule.
func TestVisibleTo(t *testing.T) {
	creator := "user-1"
	personal := View{Visibility: VisibilityPersonal, CreatedBy: &creator}
	if !visibleTo(personal, "user-1") {
		t.Fatalf("the creator must see its personal view")
	}
	if visibleTo(personal, "user-2") {
		t.Fatalf("a personal view must not be visible to another user")
	}
	if visibleTo(View{Visibility: VisibilityPersonal}, "user-2") {
		t.Fatalf("a personal view without a creator is visible to nobody")
	}
	if !visibleTo(View{Visibility: VisibilityPublic}, "user-2") {
		t.Fatalf("a public view is visible to every reader")
	}
}

// TestCopyName pins the duplicate naming: the copy suffix, a counter for
// uniqueness and truncation to the name limit.
func TestCopyName(t *testing.T) {
	taken := map[string]bool{}
	if got := copyName("源视图", func(string) bool { return false }); got != "源视图 副本" {
		t.Fatalf("copy name = %q", got)
	}
	taken["源视图 副本"] = true
	taken["源视图 副本 2"] = true
	if got := copyName("源视图", func(name string) bool { return taken[name] }); got != "源视图 副本 3" {
		t.Fatalf("copy name = %q", got)
	}
	long := ""
	for i := 0; i < data.MaxNameLength; i++ {
		long += "字"
	}
	name := copyName(long, func(string) bool { return false })
	if len([]rune(name)) > data.MaxNameLength {
		t.Fatalf("copy name too long: %d runes", len([]rune(name)))
	}
}

// TestNormalizeAndParse pins the name and enum parsing of the request body.
func TestNormalizeAndParse(t *testing.T) {
	if _, err := normalizeViewName("  "); err == nil {
		t.Fatalf("an empty name must be refused")
	}
	name, err := normalizeViewName("  ok  ")
	if err != nil || name != "ok" {
		t.Fatalf("name = %q, %v", name, err)
	}
	if _, err := parseType("kanban"); err == nil {
		t.Fatalf("kanban must be refused")
	}
	if viewType, err := parseType("grid"); err != nil || viewType != TypeGrid {
		t.Fatalf("grid = %v, %v", viewType, err)
	}
	if visibility, err := parseVisibility(""); err != nil || visibility != VisibilityPublic {
		t.Fatalf("default visibility = %v, %v", visibility, err)
	}
	if _, err := parseVisibility("restricted"); err == nil {
		t.Fatalf("restricted visibility must be refused")
	}
}
