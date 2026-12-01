package fieldtype_test

import (
	"errors"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
)

func registry(t *testing.T) *fieldtype.Registry {
	t.Helper()
	return fieldtype.M1()
}

func TestM1RegistryDeclaresFourteenTypes(t *testing.T) {
	reg := registry(t)
	types := reg.Types()
	if len(types) != 14 {
		t.Fatalf("registered %d types, want 14: %v", len(types), types)
	}
	want := []fieldtype.Type{
		fieldtype.Text, fieldtype.Number, fieldtype.SingleSelect, fieldtype.MultiSelect,
		fieldtype.Date, fieldtype.Checkbox, fieldtype.User, fieldtype.Phone, fieldtype.URL,
		fieldtype.AutoNumber, fieldtype.CreatedTime, fieldtype.CreatedBy,
		fieldtype.UpdatedTime, fieldtype.UpdatedBy,
	}
	for index, expected := range want {
		if types[index] != expected {
			t.Fatalf("type %d = %q, want %q", index, types[index], expected)
		}
		if !reg.Exists(expected) {
			t.Fatalf("type %q is not registered", expected)
		}
		if reg.Label(expected) == "" {
			t.Fatalf("type %q has no label", expected)
		}
	}
}

func TestSystemFieldClassification(t *testing.T) {
	reg := registry(t)
	for _, system := range []fieldtype.Type{
		fieldtype.CreatedTime, fieldtype.CreatedBy,
		fieldtype.UpdatedTime, fieldtype.UpdatedBy,
	} {
		if !reg.IsSystem(system) {
			t.Errorf("%q must be a system type", system)
		}
		if reg.CanBeRequired(system) {
			t.Errorf("%q must not accept required", system)
		}
		if reg.CanBeUnique(system) {
			t.Errorf("%q must not accept unique", system)
		}
		if reg.CanBePrimary(system) {
			t.Errorf("%q must not be primary", system)
		}
	}
	for _, writable := range []fieldtype.Type{
		fieldtype.Text, fieldtype.Number, fieldtype.SingleSelect, fieldtype.MultiSelect,
		fieldtype.Date, fieldtype.Checkbox, fieldtype.User, fieldtype.Phone, fieldtype.URL,
	} {
		if reg.IsSystem(writable) {
			t.Errorf("%q must be client-writable", writable)
		}
		if !reg.CanBeRequired(writable) {
			t.Errorf("%q must accept required", writable)
		}
	}
	// The auto-number field is created by an administrator but its values are
	// assigned by the server, like the four system fields.
	if reg.IsSystem(fieldtype.AutoNumber) {
		t.Error("auto_number must be client-creatable")
	}
	if !reg.IsServerAssigned(fieldtype.AutoNumber) {
		t.Error("auto_number values must be server assigned")
	}
	for _, system := range []fieldtype.Type{
		fieldtype.CreatedTime, fieldtype.CreatedBy, fieldtype.UpdatedTime, fieldtype.UpdatedBy,
	} {
		if !reg.IsServerAssigned(system) {
			t.Errorf("%q values must be server assigned", system)
		}
	}
	if reg.IsServerAssigned(fieldtype.Text) {
		t.Error("text values are client writable")
	}
}

func TestPrimaryAndUniqueRules(t *testing.T) {
	reg := registry(t)
	primaries := map[fieldtype.Type]bool{
		fieldtype.Text: true, fieldtype.Number: true, fieldtype.Date: true,
		fieldtype.Phone: true, fieldtype.URL: true,
	}
	uniques := map[fieldtype.Type]bool{
		fieldtype.Text: true, fieldtype.Number: true, fieldtype.Date: true,
		fieldtype.Phone: true, fieldtype.URL: true, fieldtype.SingleSelect: true,
	}
	for _, fieldType := range fieldtype.M1Types() {
		if got, want := reg.CanBePrimary(fieldType), primaries[fieldType]; got != want {
			t.Errorf("CanBePrimary(%q) = %v, want %v", fieldType, got, want)
		}
		if got, want := reg.CanBeUnique(fieldType), uniques[fieldType]; got != want {
			t.Errorf("CanBeUnique(%q) = %v, want %v", fieldType, got, want)
		}
	}
}

func TestIndexStrategyPerType(t *testing.T) {
	reg := registry(t)
	want := map[fieldtype.Type]fieldtype.IndexKind{
		fieldtype.Text: fieldtype.IndexNone, fieldtype.Number: fieldtype.IndexBTreeNumber,
		fieldtype.SingleSelect: fieldtype.IndexBTreeText, fieldtype.MultiSelect: fieldtype.IndexGIN,
		fieldtype.Date: fieldtype.IndexBTreeDate, fieldtype.Checkbox: fieldtype.IndexBTreeText,
		fieldtype.User: fieldtype.IndexGIN, fieldtype.Phone: fieldtype.IndexNone,
		fieldtype.URL: fieldtype.IndexNone, fieldtype.AutoNumber: fieldtype.IndexBTreeText,
		fieldtype.CreatedTime: fieldtype.IndexNone, fieldtype.CreatedBy: fieldtype.IndexNone,
		fieldtype.UpdatedTime: fieldtype.IndexNone, fieldtype.UpdatedBy: fieldtype.IndexNone,
	}
	for fieldType, expected := range want {
		if got := reg.IndexKind(fieldType); got != expected {
			t.Errorf("IndexKind(%q) = %q, want %q", fieldType, got, expected)
		}
	}
}

func TestOperatorMatrixIsClosed(t *testing.T) {
	reg := registry(t)
	known := map[string]bool{}
	for _, op := range fieldtype.OpSet {
		known[op] = true
	}
	for _, fieldType := range fieldtype.M1Types() {
		operators := reg.Operators(fieldType)
		if len(operators) == 0 {
			t.Errorf("%q declares no operators", fieldType)
		}
		for _, op := range operators {
			if !known[op] {
				t.Errorf("%q declares unknown operator %q", fieldType, op)
			}
			if !reg.SupportsOperator(fieldType, op) {
				t.Errorf("%q does not report %q", fieldType, op)
			}
		}
	}
	if !reg.SupportsOperator(fieldtype.Number, fieldtype.OpGt) {
		t.Error("number must support gt")
	}
	if reg.SupportsOperator(fieldtype.Text, fieldtype.OpGt) {
		t.Error("text must not support gt")
	}
	if reg.SupportsOperator(fieldtype.MultiSelect, fieldtype.OpEq) {
		t.Error("multi select must not support eq")
	}
	if reg.Comparable(fieldtype.Text) || !reg.Comparable(fieldtype.Number) || !reg.Comparable(fieldtype.Date) {
		t.Error("comparability matrix is wrong")
	}
}

func TestDefaultProperties(t *testing.T) {
	reg := registry(t)
	cases := []struct {
		fieldType fieldtype.Type
		key       string
		want      any
	}{
		{fieldtype.Text, "max_length", int64(100000)},
		{fieldtype.Number, "precision", int64(0)},
		{fieldtype.Date, "format", "date"},
		{fieldtype.Checkbox, "default", false},
		{fieldtype.User, "multiple", false},
	}
	for _, tc := range cases {
		property := reg.DefaultProperty(tc.fieldType)
		if got := property[tc.key]; got != tc.want {
			t.Errorf("default %q.%s = %v, want %v", tc.fieldType, tc.key, got, tc.want)
		}
	}
}

func TestValidatePropertyRejectsUnknownAttribute(t *testing.T) {
	reg := registry(t)
	_, err := reg.ValidateProperty(fieldtype.Number, map[string]any{"format": "date"})
	if err == nil {
		t.Fatal("a date format on a number field must be rejected")
	}
	var invalid *fieldtype.ValidationError
	if !errors.As(err, &invalid) {
		t.Fatalf("error %T is not a ValidationError", err)
	}
	if len(invalid.Errors) != 1 || invalid.Errors[0].Attribute != "property.format" {
		t.Fatalf("unexpected diagnostics: %+v", invalid.Errors)
	}
}

func TestValidatePropertyBounds(t *testing.T) {
	reg := registry(t)
	cases := []struct {
		name      string
		fieldType fieldtype.Type
		property  map[string]any
		attribute string
	}{
		{"max length too small", fieldtype.Text, map[string]any{"max_length": 0}, "property.max_length"},
		{"max length too large", fieldtype.Text, map[string]any{"max_length": 100001}, "property.max_length"},
		{"precision too large", fieldtype.Number, map[string]any{"precision": 7}, "property.precision"},
		{"min above max", fieldtype.Number, map[string]any{"min": "5", "max": "1"}, "property.min"},
		{"bad min", fieldtype.Number, map[string]any{"min": "abc"}, "property.min"},
		{"bad date format", fieldtype.Date, map[string]any{"format": "week"}, "property.format"},
		{"timezone without datetime", fieldtype.Date, map[string]any{"format": "date", "timezone": "UTC"}, "property.timezone"},
		{"unknown timezone", fieldtype.Date, map[string]any{"format": "datetime", "timezone": "Mars/Olympus"}, "property.timezone"},
		{"checkbox default not bool", fieldtype.Checkbox, map[string]any{"default": "yes"}, "property.default"},
		{"user multiple not bool", fieldtype.User, map[string]any{"multiple": 1}, "property.multiple"},
		{"property on select", fieldtype.SingleSelect, map[string]any{"precision": 2}, "property.precision"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := reg.ValidateProperty(tc.fieldType, tc.property)
			if err == nil {
				t.Fatalf("%s: expected a validation error", tc.name)
			}
			var invalid *fieldtype.ValidationError
			if !errors.As(err, &invalid) {
				t.Fatalf("%s: error %T is not a ValidationError", tc.name, err)
			}
			found := false
			for _, diagnostic := range invalid.Errors {
				if diagnostic.Attribute == tc.attribute {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s: diagnostics %+v do not mention %s", tc.name, invalid.Errors, tc.attribute)
			}
		})
	}
}

func TestValidatePropertyCanonicalizes(t *testing.T) {
	reg := registry(t)
	property, err := reg.ValidateProperty(fieldtype.Number, map[string]any{"precision": 2, "min": 1.5, "max": "10.00"})
	if err != nil {
		t.Fatalf("validate number property: %v", err)
	}
	if property["precision"] != int64(2) {
		t.Fatalf("precision = %v", property["precision"])
	}
	if property["min"] != "1.5" || property["max"] != "10" {
		t.Fatalf("min/max = %v/%v, want canonical 1.5/10", property["min"], property["max"])
	}
	property, err = reg.ValidateProperty(fieldtype.Date, nil)
	if err != nil {
		t.Fatalf("default date property: %v", err)
	}
	if property["format"] != "date" {
		t.Fatalf("date default format = %v", property["format"])
	}
}

func TestNormalizeText(t *testing.T) {
	reg := registry(t)
	property, _ := reg.ValidateProperty(fieldtype.Text, map[string]any{"max_length": 3})
	ctx := fieldtype.ValueContext{Property: property}
	if value, err := reg.NormalizeValue(fieldtype.Text, ctx, "abc"); err != nil || value != "abc" {
		t.Fatalf("normalize text: %v %v", value, err)
	}
	if _, err := reg.NormalizeValue(fieldtype.Text, ctx, "abcd"); err == nil {
		t.Fatal("text longer than max_length must be rejected")
	}
	if _, err := reg.NormalizeValue(fieldtype.Text, ctx, 12); err == nil {
		t.Fatal("non-string text must be rejected")
	}
	if value, err := reg.NormalizeValue(fieldtype.Text, ctx, nil); err != nil || value != nil {
		t.Fatalf("null clears the value: %v %v", value, err)
	}
}

func TestNormalizeNumber(t *testing.T) {
	reg := registry(t)
	property, _ := reg.ValidateProperty(fieldtype.Number, map[string]any{"precision": 2, "min": "-10", "max": "100"})
	ctx := fieldtype.ValueContext{Property: property}
	cases := []struct{ raw, want string }{
		{"1.50", "1.5"},
		{"007", "7"},
		{"-0", "0"},
		{" 1.5", ""},
		{"1e3", ""},
		{"1.234", ""},
		{"-10.5", ""},
		{"101", ""},
	}
	for _, tc := range cases {
		value, err := reg.NormalizeValue(fieldtype.Number, ctx, tc.raw)
		if tc.want == "" {
			if err == nil {
				t.Errorf("number %q must be rejected, got %v", tc.raw, value)
			}
			continue
		}
		if err != nil {
			t.Errorf("number %q: %v", tc.raw, err)
			continue
		}
		if value != tc.want {
			t.Errorf("number %q = %v, want %q", tc.raw, value, tc.want)
		}
	}
}

func TestNormalizeSelects(t *testing.T) {
	reg := registry(t)
	options := []fieldtype.Option{{ID: "o1", Name: "A"}, {ID: "o2", Name: "B"}}
	ctx := fieldtype.ValueContext{Options: options, Property: map[string]any{}}
	if value, err := reg.NormalizeValue(fieldtype.SingleSelect, ctx, "o1"); err != nil || value != "o1" {
		t.Fatalf("single select: %v %v", value, err)
	}
	if _, err := reg.NormalizeValue(fieldtype.SingleSelect, ctx, "missing"); err == nil {
		t.Fatal("unknown option must be rejected")
	}
	value, err := reg.NormalizeValue(fieldtype.MultiSelect, ctx, []any{"o1", "o2", "o1"})
	if err != nil {
		t.Fatalf("multi select: %v", err)
	}
	list, ok := value.([]string)
	if !ok || len(list) != 2 || list[0] != "o1" || list[1] != "o2" {
		t.Fatalf("multi select dedupe = %#v", value)
	}
	if _, err := reg.NormalizeValue(fieldtype.MultiSelect, ctx, []any{"o1", "zzz"}); err == nil {
		t.Fatal("unknown multi option must be rejected")
	}
}

func TestNormalizeDate(t *testing.T) {
	reg := registry(t)
	dateCtx := fieldtype.ValueContext{Property: map[string]any{"format": "date"}}
	if value, err := reg.NormalizeValue(fieldtype.Date, dateCtx, "2025-05-01"); err != nil || value != "2025-05-01" {
		t.Fatalf("date: %v %v", value, err)
	}
	if _, err := reg.NormalizeValue(fieldtype.Date, dateCtx, "2025-13-01"); err == nil {
		t.Fatal("invalid date must be rejected")
	}
	dateTimeCtx := fieldtype.ValueContext{Property: map[string]any{"format": "datetime"}}
	if value, err := reg.NormalizeValue(fieldtype.Date, dateTimeCtx, "2025-05-01T10:00:00+08:00"); err != nil ||
		value != "2025-05-01T02:00:00Z" {
		t.Fatalf("datetime: %v %v", value, err)
	}
	if value, err := reg.NormalizeValue(fieldtype.Date, dateTimeCtx, "2025-05-01T10:00:00"); err != nil ||
		value != "2025-05-01T10:00:00Z" {
		t.Fatalf("naive datetime is UTC: %v %v", value, err)
	}
	shanghai := fieldtype.ValueContext{Property: map[string]any{"format": "datetime", "timezone": "Asia/Shanghai"}}
	if value, err := reg.NormalizeValue(fieldtype.Date, shanghai, "2025-05-01T10:00:00"); err != nil ||
		value != "2025-05-01T02:00:00Z" {
		t.Fatalf("zoned naive datetime: %v %v", value, err)
	}
}

func TestNormalizeRemainingTypes(t *testing.T) {
	reg := registry(t)
	if value, err := reg.NormalizeValue(fieldtype.Checkbox, fieldtype.ValueContext{}, true); err != nil || value != true {
		t.Fatalf("checkbox: %v %v", value, err)
	}
	if _, err := reg.NormalizeValue(fieldtype.Checkbox, fieldtype.ValueContext{}, "true"); err == nil {
		t.Fatal("string is not a boolean")
	}
	userSingle := fieldtype.ValueContext{Property: map[string]any{"multiple": false}}
	if value, err := reg.NormalizeValue(fieldtype.User, userSingle, " u1 "); err != nil || value != "u1" {
		t.Fatalf("user: %v %v", value, err)
	}
	userMulti := fieldtype.ValueContext{Property: map[string]any{"multiple": true}}
	value, err := reg.NormalizeValue(fieldtype.User, userMulti, []any{"u1", "u1", "u2"})
	if err != nil {
		t.Fatalf("multi user: %v", err)
	}
	if list, ok := value.([]string); !ok || len(list) != 2 {
		t.Fatalf("multi user dedupe = %#v", value)
	}
	if _, err := reg.NormalizeValue(fieldtype.Phone, fieldtype.ValueContext{}, "12"); err == nil {
		t.Fatal("phone with two digits must be rejected")
	}
	if _, err := reg.NormalizeValue(fieldtype.Phone, fieldtype.ValueContext{}, "+86 (10) 1234-5678"); err != nil {
		t.Fatal("international phone must be accepted")
	}
	if _, err := reg.NormalizeValue(fieldtype.URL, fieldtype.ValueContext{}, "ftp://example.com"); err == nil {
		t.Fatal("non http url must be rejected")
	}
	if value, err := reg.NormalizeValue(fieldtype.URL, fieldtype.ValueContext{}, "https://example.com/a"); err != nil || value != "https://example.com/a" {
		t.Fatalf("url: %v %v", value, err)
	}
	if value, err := reg.NormalizeValue(fieldtype.AutoNumber, fieldtype.ValueContext{}, 12); err != nil || value != int64(12) {
		t.Fatalf("auto number: %v %v", value, err)
	}
	if value, err := reg.NormalizeValue(fieldtype.CreatedTime, fieldtype.ValueContext{}, "2025-05-01T00:00:00Z"); err != nil || value != "2025-05-01T00:00:00Z" {
		t.Fatalf("timestamp: %v %v", value, err)
	}
}

func TestConversionWhitelist(t *testing.T) {
	reg := registry(t)
	allowed := [][2]fieldtype.Type{
		{fieldtype.Text, fieldtype.SingleSelect}, {fieldtype.Text, fieldtype.MultiSelect},
		{fieldtype.SingleSelect, fieldtype.Text}, {fieldtype.MultiSelect, fieldtype.Text},
		{fieldtype.Number, fieldtype.Text}, {fieldtype.Date, fieldtype.Text},
		{fieldtype.Checkbox, fieldtype.Text},
	}
	for _, pair := range allowed {
		if !reg.CanConvert(pair[0], pair[1]) {
			t.Errorf("%s -> %s must be allowed", pair[0], pair[1])
		}
	}
	rejected := [][2]fieldtype.Type{
		{fieldtype.Checkbox, fieldtype.Number}, {fieldtype.Number, fieldtype.Date},
		{fieldtype.Text, fieldtype.Number}, {fieldtype.User, fieldtype.Text},
		{fieldtype.SingleSelect, fieldtype.MultiSelect}, {fieldtype.Number, fieldtype.Checkbox},
	}
	for _, pair := range rejected {
		if reg.CanConvert(pair[0], pair[1]) {
			t.Errorf("%s -> %s must be rejected", pair[0], pair[1])
		}
	}
}

func TestConvertValues(t *testing.T) {
	reg := registry(t)
	created := []string{}
	ctx := fieldtype.ConvertContext{
		TargetOptions: []fieldtype.Option{},
		OptionFor: func(label string) (string, error) {
			created = append(created, label)
			return "opt_" + label, nil
		},
	}
	value, err := reg.ConvertValue(fieldtype.Text, "完成", fieldtype.SingleSelect, ctx)
	if err != nil || value != "opt_完成" {
		t.Fatalf("text->single select: %v %v", value, err)
	}
	value, err = reg.ConvertValue(fieldtype.Text, "进行中", fieldtype.MultiSelect, ctx)
	if err != nil {
		t.Fatalf("text->multi select: %v", err)
	}
	if list, ok := value.([]string); !ok || len(list) != 1 || list[0] != "opt_进行中" {
		t.Fatalf("text->multi select = %#v", value)
	}
	if len(created) != 2 {
		t.Fatalf("options created = %v", created)
	}
	selectCtx := fieldtype.ConvertContext{SourceOptions: []fieldtype.Option{{ID: "o1", Name: "高"}, {ID: "o2", Name: "低"}}}
	value, err = reg.ConvertValue(fieldtype.SingleSelect, "o1", fieldtype.Text, selectCtx)
	if err != nil || value != "高" {
		t.Fatalf("single select->text: %v %v", value, err)
	}
	value, err = reg.ConvertValue(fieldtype.MultiSelect, []any{"o1", "o2"}, fieldtype.Text, selectCtx)
	if err != nil || value != "高, 低" {
		t.Fatalf("multi select->text: %v %v", value, err)
	}
	value, err = reg.ConvertValue(fieldtype.Number, "1.50", fieldtype.Text, fieldtype.ConvertContext{})
	if err != nil || value != "1.5" {
		t.Fatalf("number->text: %v %v", value, err)
	}
	value, err = reg.ConvertValue(fieldtype.Checkbox, true, fieldtype.Text, fieldtype.ConvertContext{})
	if err != nil || value != "true" {
		t.Fatalf("checkbox->text: %v %v", value, err)
	}
	if _, err := reg.ConvertValue(fieldtype.Number, "1", fieldtype.Date, fieldtype.ConvertContext{}); err == nil {
		t.Fatal("number->date must be rejected")
	}
}

func TestOptionsValidation(t *testing.T) {
	if err := fieldtype.ValidateOptions([]fieldtype.Option{{ID: "1", Name: "A"}}, 2000); err != nil {
		t.Fatalf("valid options: %v", err)
	}
	cases := [][]fieldtype.Option{
		{},
		{{ID: "1", Name: "A"}, {ID: "1", Name: "B"}},
		{{ID: "1", Name: "A"}, {ID: "2", Name: "a"}},
		{{ID: "", Name: "A"}},
		{{ID: "1", Name: ""}},
	}
	for index, options := range cases {
		if err := fieldtype.ValidateOptions(options, 2000); err == nil {
			t.Errorf("case %d must be rejected", index)
		}
	}
	many := make([]fieldtype.Option, 3)
	for index := range many {
		many[index] = fieldtype.Option{ID: string(rune('a' + index)), Name: string(rune('a' + index))}
	}
	if err := fieldtype.ValidateOptions(many, 2); err == nil {
		t.Error("option count cap must be enforced")
	}
}

func TestRegistryExtensionPoint(t *testing.T) {
	empty, err := fieldtype.New()
	if err != nil {
		t.Fatalf("build empty registry: %v", err)
	}
	if len(empty.Types()) != 0 {
		t.Fatal("a fresh registry is empty")
	}
	custom := fieldtype.Registration{
		Type:              fieldtype.Type("link"),
		Label:             "单向关联",
		Kind:              fieldtype.KindText,
		Index:             fieldtype.IndexSpec{},
		Operators:         []string{fieldtype.OpEq, fieldtype.OpNeq, fieldtype.OpIsEmpty, fieldtype.OpIsNotEmpty},
		Default:           map[string]any{},
		NormalizeProperty: func(input map[string]any) (map[string]any, error) { return map[string]any{}, nil },
		NormalizeValue:    func(raw any, _ fieldtype.ValueContext) (any, error) { return raw, nil },
	}
	reg, err := fieldtype.New(custom)
	if err != nil {
		t.Fatalf("register link: %v", err)
	}
	// A declaration is fixed at construction: a duplicate fails there, not on
	// a later Register call.
	if _, err := fieldtype.New(custom, custom); err == nil {
		t.Fatal("duplicate registration must fail")
	}
	if !reg.Exists(fieldtype.Type("link")) {
		t.Fatal("link must be registered")
	}
	if value, err := reg.NormalizeValue(fieldtype.Type("link"), fieldtype.ValueContext{}, "rec1"); err != nil || value != "rec1" {
		t.Fatalf("link normalization: %v %v", value, err)
	}
}

func TestCanonicalDecimal(t *testing.T) {
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{"1.50", "1.5", true},
		{"0001", "1", true},
		{"-0.0", "0", true},
		{"-1.200", "-1.2", true},
		{"1.", "", false},
		{".5", "", false},
		{"1e3", "", false},
		{"+1", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := fieldtype.CanonicalDecimal(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("CanonicalDecimal(%q) = %q,%v want %q,%v", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
	if fieldtype.CompareDecimals("1.5", "1.50") != 0 {
		t.Error("1.5 and 1.50 must compare equal")
	}
	if fieldtype.CompareDecimals("-2", "1") != -1 {
		t.Error("-2 < 1")
	}
}
