package fieldtype_test

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// declaration builds a minimal complete registration for one type. The
// normalizers are deliberate no-ops: these tests are about the set of
// declarations a registry holds, not about one type's value semantics.
func declaration(t fieldtype.Type, index fieldtype.IndexSpec) fieldtype.Registration {
	return fieldtype.Registration{
		Type:  t,
		Label: string(t),
		Kind:  fieldtype.KindText,
		Index: index,
		NormalizeProperty: func(map[string]any) (map[string]any, error) {
			return map[string]any{}, nil
		},
		NormalizeValue: func(raw any, _ fieldtype.ValueContext) (any, error) { return raw, nil },
	}
}

// TestRegistriesAreIndependent is the red case of "registry 只有一个持有者":
// a registry is a value the composition builds, so two of them never share a
// declaration set. The process-wide registry of the old API made the same
// build answer "link exists" or not depending on who registered first.
func TestRegistriesAreIndependent(t *testing.T) {
	textOnly, err := fieldtype.New(declaration(fieldtype.Text, fieldtype.IndexSpec{Kind: fieldtype.IndexBTreeNumber}))
	if err != nil {
		t.Fatalf("build text registry: %v", err)
	}
	customOnly, err := fieldtype.New(declaration(fieldtype.Type("custom_score"), fieldtype.IndexSpec{Kind: fieldtype.IndexGIN}))
	if err != nil {
		t.Fatalf("build custom registry: %v", err)
	}
	if !textOnly.Exists(fieldtype.Text) {
		t.Fatal("the text registry must know text")
	}
	if customOnly.Exists(fieldtype.Text) {
		t.Fatal("the custom registry must not inherit another registration")
	}
	if textOnly.Exists(fieldtype.Type("custom_score")) {
		t.Fatal("the text registry must not learn the custom type")
	}
	if got := textOnly.IndexKind(fieldtype.Text); got != fieldtype.IndexBTreeNumber {
		t.Fatalf("text index kind = %q, want the strategy this registry declared", got)
	}
	// The M1 registry is a different value again: text is unindexed there.
	if got := fieldtype.M1().IndexKind(fieldtype.Text); got != fieldtype.IndexNone {
		t.Fatalf("M1 text index kind = %q, want none", got)
	}
}

// TestConstructorRejectsBrokenDeclarations proves the construction is where a
// declaration problem surfaces: nothing may be silently overridden later.
func TestConstructorRejectsBrokenDeclarations(t *testing.T) {
	noProperty := declaration(fieldtype.Text, fieldtype.IndexSpec{})
	noProperty.NormalizeProperty = nil
	noValue := declaration(fieldtype.Text, fieldtype.IndexSpec{})
	noValue.NormalizeValue = nil
	unknownIndex := declaration(fieldtype.Text, fieldtype.IndexSpec{Kind: fieldtype.IndexKind("hash")})
	emptyType := declaration(fieldtype.Type(""), fieldtype.IndexSpec{})
	cases := []struct {
		name string
		regs []fieldtype.Registration
	}{
		{"no type", []fieldtype.Registration{emptyType}},
		{"no property normalizer", []fieldtype.Registration{noProperty}},
		{"no value normalizer", []fieldtype.Registration{noValue}},
		{"unknown index kind", []fieldtype.Registration{unknownIndex}},
		{"duplicate type", []fieldtype.Registration{declaration(fieldtype.Text, fieldtype.IndexSpec{}), declaration(fieldtype.Text, fieldtype.IndexSpec{})}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := fieldtype.New(tc.regs...); err == nil {
				t.Fatalf("%s: construction must fail", tc.name)
			}
		})
	}
}

// TestIndexSpecIsDeclaredPerType is the red case of "索引策略来自 Registration":
// every index decision lives in the declaration, so a new type needs no case
// anywhere else. The matrix is the one data/index.go used to hold in a switch.
func TestIndexSpecIsDeclaredPerType(t *testing.T) {
	reg := fieldtype.M1()
	cases := []struct {
		fieldType fieldtype.Type
		want      fieldtype.IndexSpec
	}{
		{fieldtype.Text, fieldtype.IndexSpec{Kind: fieldtype.IndexNone}},
		{fieldtype.Number, fieldtype.IndexSpec{Kind: fieldtype.IndexBTreeNumber}},
		{fieldtype.SingleSelect, fieldtype.IndexSpec{Kind: fieldtype.IndexBTreeText, Grouped: true}},
		{fieldtype.MultiSelect, fieldtype.IndexSpec{Kind: fieldtype.IndexGIN}},
		{fieldtype.Date, fieldtype.IndexSpec{Kind: fieldtype.IndexBTreeDate, Grouped: true}},
		{fieldtype.Checkbox, fieldtype.IndexSpec{Kind: fieldtype.IndexBTreeText, Grouped: true}},
		{fieldtype.User, fieldtype.IndexSpec{Kind: fieldtype.IndexGIN, Grouped: true}},
		{fieldtype.Phone, fieldtype.IndexSpec{Kind: fieldtype.IndexNone}},
		{fieldtype.URL, fieldtype.IndexSpec{Kind: fieldtype.IndexNone}},
		{fieldtype.AutoNumber, fieldtype.IndexSpec{Kind: fieldtype.IndexBTreeText}},
		{fieldtype.CreatedTime, fieldtype.IndexSpec{Kind: fieldtype.IndexNone}},
		{fieldtype.CreatedBy, fieldtype.IndexSpec{Kind: fieldtype.IndexNone}},
		{fieldtype.UpdatedTime, fieldtype.IndexSpec{Kind: fieldtype.IndexNone}},
		{fieldtype.UpdatedBy, fieldtype.IndexSpec{Kind: fieldtype.IndexNone}},
	}
	for _, tc := range cases {
		if got := reg.IndexSpec(tc.fieldType); got != tc.want {
			t.Errorf("IndexSpec(%q) = %+v, want %+v", tc.fieldType, got, tc.want)
		}
	}
	// A type the package has never heard of carries its own strategy too.
	custom, err := fieldtype.New(declaration(fieldtype.Type("custom_score"), fieldtype.IndexSpec{Kind: fieldtype.IndexGIN, Grouped: true}))
	if err != nil {
		t.Fatalf("build custom registry: %v", err)
	}
	if got := custom.IndexSpec(fieldtype.Type("custom_score")); got != (fieldtype.IndexSpec{Kind: fieldtype.IndexGIN, Grouped: true}) {
		t.Fatalf("custom IndexSpec = %+v", got)
	}
}

// TestRequireStatesTheDependency: a constructor that forgot the registry fails
// while the graph is built instead of reading a process-wide one.
func TestRequireStatesTheDependency(t *testing.T) {
	reg := fieldtype.M1()
	if got := fieldtype.Require(reg); got != reg {
		t.Fatal("Require must return the registry it was given")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("Require(nil) must fail during composition")
		}
	}()
	fieldtype.Require(nil)
}
