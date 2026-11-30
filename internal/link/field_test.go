package link_test

import (
	"errors"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
	"github.com/oklog/ulid/v2"
)

// newRegistry registers the link type in an empty registry so the unit tests
// never depend on the process registry being wired.
func newRegistry(t *testing.T) *fieldtype.Registry {
	t.Helper()
	reg := fieldtype.NewRegistry()
	if err := link.RegisterFieldType(reg); err != nil {
		t.Fatalf("register link: %v", err)
	}
	return reg
}

func TestRegisterFieldTypeDeclaresLink(t *testing.T) {
	reg := newRegistry(t)
	if !reg.Exists(fieldtype.Link) {
		t.Fatal("link is not registered")
	}
	registration, ok := reg.Lookup(fieldtype.Link)
	if !ok {
		t.Fatal("link declaration is missing")
	}
	if registration.Kind != fieldtype.KindLinkID {
		t.Fatalf("kind = %q, want %q", registration.Kind, fieldtype.KindLinkID)
	}
	if registration.Comparable {
		t.Error("link must not be comparable")
	}
	if registration.PrimaryAllowed {
		t.Error("link must not be a primary field")
	}
	if registration.UniqueAllowed {
		t.Error("link must not be unique")
	}
	if !registration.RequiredAllowed {
		t.Error("link should accept the required flag")
	}
	if registration.System || registration.ServerAssigned {
		t.Error("link is a client-writable field")
	}
	if registration.Index != fieldtype.IndexBTreeText {
		t.Errorf("index = %q, want %q", registration.Index, fieldtype.IndexBTreeText)
	}
	if len(registration.Conversions) != 0 {
		t.Errorf("link must not convert to anything, got %v", registration.Conversions)
	}
	want := []string{"eq", "neq", "is_empty", "is_not_empty"}
	if len(registration.Operators) != len(want) {
		t.Fatalf("operators = %v, want %v", registration.Operators, want)
	}
	for i, op := range want {
		if registration.Operators[i] != op {
			t.Fatalf("operators = %v, want %v", registration.Operators, want)
		}
	}
}

func TestRegisterFieldTypeTwiceFails(t *testing.T) {
	reg := newRegistry(t)
	if err := link.RegisterFieldType(reg); err == nil {
		t.Fatal("a duplicate registration must be an error")
	}
}

func TestLinkPropertyValidation(t *testing.T) {
	reg := newRegistry(t)
	target := ulid.Make().String()

	valid := map[string]any{"target_table_id": target}
	property, err := reg.ValidateProperty(fieldtype.Link, valid)
	if err != nil {
		t.Fatalf("valid property rejected: %v", err)
	}
	if property["target_table_id"] != target {
		t.Fatalf("target_table_id = %v, want %q", property["target_table_id"], target)
	}

	for name, input := range map[string]map[string]any{
		"missing":      nil,
		"empty object": {},
		"empty value":  {"target_table_id": ""},
		"wrong type":   {"target_table_id": 42},
		"unknown key":  {"target_table_id": target, "mirror": true},
		"not an id":    {"target_table_id": "not-a-table"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := reg.ValidateProperty(fieldtype.Link, input)
			if err == nil {
				t.Fatalf("property %v must be rejected", input)
			}
			var invalid *fieldtype.ValidationError
			if !errors.As(err, &invalid) {
				t.Fatalf("error = %T, want *fieldtype.ValidationError", err)
			}
			if got := invalid.Errors[0].Attribute; got != "property.target_table_id" && got != "property.mirror" {
				t.Fatalf("attribute = %q", got)
			}
		})
	}
}

func TestLinkValueNormalization(t *testing.T) {
	reg := newRegistry(t)
	ctx := fieldtype.ValueContext{Property: map[string]any{"target_table_id": ulid.Make().String()}}
	target := ulid.Make().String()

	for name, raw := range map[string]any{
		"string": target,
		"object": map[string]any{"id": target, "label": "ignored"},
	} {
		t.Run(name, func(t *testing.T) {
			value, err := reg.NormalizeValue(fieldtype.Link, ctx, raw)
			if err != nil {
				t.Fatalf("normalize %v: %v", raw, err)
			}
			if value != target {
				t.Fatalf("value = %v, want the stored id %q", value, target)
			}
		})
	}

	for name, raw := range map[string]any{
		"object without id":     map[string]any{"label": "x"},
		"object with id number": map[string]any{"id": 7},
		"number":                7,
		"array":                 []any{target},
		"blank":                 "   ",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := reg.NormalizeValue(fieldtype.Link, ctx, raw); err == nil {
				t.Fatalf("value %v must be rejected", raw)
			}
		})
	}

	value, err := reg.NormalizeValue(fieldtype.Link, ctx, nil)
	if err != nil || value != nil {
		t.Fatalf("null clears the cell: value=%v err=%v", value, err)
	}
}

func TestLinkTypeIsOutsideTheConversionWhitelist(t *testing.T) {
	reg := fieldtype.M1()
	if err := link.RegisterFieldType(reg); err != nil {
		t.Fatalf("register link: %v", err)
	}
	for _, source := range reg.Types() {
		if source == fieldtype.Link {
			continue
		}
		if reg.CanConvert(source, fieldtype.Link) {
			t.Errorf("%s must not convert to link", source)
		}
		if reg.CanConvert(fieldtype.Link, source) {
			t.Errorf("link must not convert to %s", source)
		}
	}
	if _, err := reg.ConvertValue(fieldtype.Link, "value", fieldtype.Text, fieldtype.ConvertContext{}); !errors.Is(err, fieldtype.ErrConversionNotAllowed) {
		t.Fatalf("ConvertValue(link, text) = %v, want ErrConversionNotAllowed", err)
	}
}
