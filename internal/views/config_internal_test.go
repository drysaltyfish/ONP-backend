package views

import (
	"encoding/json"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
)

func field(id string, position int) data.Field {
	return data.Field{ID: id, Position: position, Type: fieldtype.Text}
}

func width(value int) *int { return &value }

// testRegistry is the declaration set these unit tests validate against. The
// view helpers take it from the service in production; the rules under test
// are the M1 declarations.
func testRegistry() *fieldtype.Registry { return fieldtype.M1() }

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

// TestApplySectionsDecodesEverySection pins the section decoding of M2: the
// group, form and type-specific members are stored, an empty or null section
// clears its member, a mistyped member is a validation failure and an unknown
// section is still refused.
func TestApplySectionsDecodesEverySection(t *testing.T) {
	raw := map[string]json.RawMessage{}
	payload := `{"group":["a","b"],"form":{"title":"报名"},"date_field":"d",` +
		`"start_field":"s","end_field":"e"}`
	if err := json.Unmarshal([]byte(payload), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	cfg, err := applySections(Config{}, raw)
	if err != nil {
		t.Fatalf("apply sections: %v", err)
	}
	if len(cfg.Group) != 2 || cfg.Group[0] != "a" || cfg.Group[1] != "b" {
		t.Fatalf("group = %v", cfg.Group)
	}
	if cfg.Form["title"] != "报名" {
		t.Fatalf("form = %v", cfg.Form)
	}
	if cfg.DateField != "d" || cfg.StartField != "s" || cfg.EndField != "e" {
		t.Fatalf("type sections = %q/%q/%q", cfg.DateField, cfg.StartField, cfg.EndField)
	}

	cleared := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(`{"group":[],"form":null,"date_field":null}`), &cleared); err != nil {
		t.Fatalf("decode clear: %v", err)
	}
	cfg, err = applySections(cfg, cleared)
	if err != nil {
		t.Fatalf("clear sections: %v", err)
	}
	if cfg.Group != nil || cfg.Form != nil || cfg.DateField != "" {
		t.Fatalf("explicit empty sections must clear their member: %+v", cfg)
	}

	for _, bad := range []string{`{"group":"a"}`, `{"group":[1]}`, `{"form":true}`, `{"date_field":3}`, `{"start_field":["a"]}`, `{"colours":true}`} {
		raw := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(bad), &raw); err != nil {
			t.Fatalf("%s: decode: %v", bad, err)
		}
		if _, err := applySections(Config{}, raw); err == nil {
			t.Fatalf("%s: expected a validation failure", bad)
		}
	}
}

// TestValidateConfigNormalizes checks the defaults and the field-list rules.
func TestValidateConfigNormalizes(t *testing.T) {
	fields := []data.Field{field("a", 0), field("b", 1)}
	cfg, err := validateConfig(fields, TypeGrid, Config{}, testRegistry())
	if err != nil {
		t.Fatalf("empty config: %v", err)
	}
	if cfg.RowHeight != RowHeightShort {
		t.Fatalf("default row height = %q", cfg.RowHeight)
	}

	if _, err := validateConfig(fields, TypeGrid, Config{Fields: []FieldSetting{{Field: "a"}, {Field: "a"}}}, testRegistry()); err == nil {
		t.Fatalf("a duplicate field must be refused")
	}
	if _, err := validateConfig(fields, TypeGrid, Config{Fields: []FieldSetting{{Field: "unknown"}}}, testRegistry()); err == nil {
		t.Fatalf("a field outside the table must be refused")
	}
	if _, err := validateConfig(fields, TypeGrid, Config{Fields: []FieldSetting{{Field: "a", Width: width(1)}}}, testRegistry()); err == nil {
		t.Fatalf("a column width below the minimum must be refused")
	}
	if _, err := validateConfig(fields, TypeGrid, Config{RowHeight: "huge"}, testRegistry()); err == nil {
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
	}}, testRegistry())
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
	plan := EffectiveRead(fields, TypeGrid, Config{
		Filter:    map[string]any{"field": "gone", "op": "is_not_empty"},
		Sort:      []query.SortKey{{Field: "gone", Direction: "asc"}, {Field: "b", Direction: "desc"}},
		Fields:    []FieldSetting{{Field: "a", Hidden: true}, {Field: "gone"}},
		RowHeight: RowHeightShort,
	}, testRegistry())
	if plan.Filter != nil {
		t.Fatalf("a filter over a deleted field must be dropped: %v", plan.Filter)
	}
	if len(plan.Sort) != 1 || plan.Sort[0].Field != "b" {
		t.Fatalf("sort = %v", plan.Sort)
	}
	if len(plan.Mask) != 1 || plan.Mask[0] != "b" {
		t.Fatalf("mask = %v, want [b]", plan.Mask)
	}
	if len(plan.Warnings) != 1 || plan.Warnings[0].Field != "gone" || plan.Warnings[0].Code != "view.field_deleted" {
		t.Fatalf("warnings = %+v", plan.Warnings)
	}
	if plan.Warnings[0].Message == "" {
		t.Fatalf("a warning must explain the degradation")
	}

	// An unlisted field stays visible; no warning without a deletion.
	plan = EffectiveRead(fields, TypeGrid, Config{Fields: []FieldSetting{{Field: "a"}}}, testRegistry())
	if len(plan.Mask) != 2 || len(plan.Warnings) != 0 {
		t.Fatalf("mask = %v, warnings = %v", plan.Mask, plan.Warnings)
	}

	// An empty field list means every field is visible (non-nil empty slice
	// when the table has no field at all).
	empty := EffectiveRead(nil, TypeGrid, Config{}, testRegistry())
	if empty.Mask == nil || len(empty.Mask) != 0 {
		t.Fatalf("empty project = %v", empty.Mask)
	}
}

// TestVisibleTo pins the personal and restricted visibility rules.
func TestVisibleTo(t *testing.T) {
	creator := "user-1"
	personal := View{Visibility: VisibilityPersonal, CreatedBy: &creator}
	if !visibleTo(personal, nil, policy.Subject{UserID: "user-1"}) {
		t.Fatalf("the creator must see its personal view")
	}
	if visibleTo(personal, nil, policy.Subject{UserID: "user-2"}) {
		t.Fatalf("a personal view must not be visible to another user")
	}
	if visibleTo(View{Visibility: VisibilityPersonal}, nil, policy.Subject{UserID: "user-2"}) {
		t.Fatalf("a personal view without a creator is visible to nobody")
	}
	if !visibleTo(View{Visibility: VisibilityPublic}, nil, policy.Subject{UserID: "user-2"}) {
		t.Fatalf("a public view is visible to every reader")
	}

	// A restricted view is visible to its creator and to the users and groups of
	// its whitelist, and a stored whitelist never widens a personal view.
	restricted := View{Visibility: VisibilityRestricted, CreatedBy: &creator}
	subjects := []Subject{{Type: SubjectUser, ID: "user-2"}, {Type: SubjectGroup, ID: "g1"}}
	if !visibleTo(restricted, subjects, policy.Subject{UserID: "user-1"}) {
		t.Fatalf("the creator must see its restricted view")
	}
	if !visibleTo(restricted, subjects, policy.Subject{UserID: "user-2"}) {
		t.Fatalf("a whitelisted user must see the restricted view")
	}
	if !visibleTo(restricted, subjects, policy.Subject{UserID: "user-3", GroupIDs: []string{"g1"}}) {
		t.Fatalf("a member of a whitelisted group must see the restricted view")
	}
	if visibleTo(restricted, subjects, policy.Subject{UserID: "user-3"}) {
		t.Fatalf("a user outside the whitelist must not see the restricted view")
	}
	if visibleTo(restricted, nil, policy.Subject{UserID: "user-3"}) {
		t.Fatalf("a restricted view without subjects is visible to its creator only")
	}
	if visibleTo(personal, subjects, policy.Subject{UserID: "user-2"}) {
		t.Fatalf("a stored whitelist must not widen a personal view")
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
	if _, err := parseType("gallery"); err == nil {
		t.Fatalf("gallery must be refused")
	}
	for _, accepted := range ViewTypes {
		if viewType, err := parseType(string(accepted)); err != nil || viewType != accepted {
			t.Fatalf("%s = %v, %v", accepted, viewType, err)
		}
	}
	if visibility, err := parseVisibility(""); err != nil || visibility != VisibilityPublic {
		t.Fatalf("default visibility = %v, %v", visibility, err)
	}
	if _, err := parseVisibility("restricted"); err == nil {
		t.Fatalf("restricted visibility must be refused")
	}
}
