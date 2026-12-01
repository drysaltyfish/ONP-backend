package fieldtype_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// TestNormalizeNumberBoundsDigits is the red case of the P2 finding "数字字段
// 的位数没有上限": a canonical decimal of more than 38 digits is accepted by
// normalization today, so the write lands in records.data and only the
// numeric cast of the btree index rejects it — as a database error mapped to
// 500 internal.error instead of 422. 38 is the declared product limit (the
// widest exact decimal the data layer declares), written literally here so the
// assertion cannot drift with the implementation.
func TestNormalizeNumberBoundsDigits(t *testing.T) {
	reg := registry(t)
	property, err := reg.ValidateProperty(fieldtype.Number, nil)
	if err != nil {
		t.Fatalf("default number property: %v", err)
	}
	ctx := fieldtype.ValueContext{Property: property}
	if value, err := reg.NormalizeValue(fieldtype.Number, ctx, strings.Repeat("9", 38)); err != nil {
		t.Fatalf("38 digits must be accepted, got %v %v", value, err)
	}
	_, err = reg.NormalizeValue(fieldtype.Number, ctx, strings.Repeat("9", 39))
	var valueErr *fieldtype.ValueError
	if !errors.As(err, &valueErr) {
		t.Fatalf("39 digits = %v, want a *ValueError (422 validation.invalid)", err)
	}
	// The property may tighten the limit: a field that declares four digits
	// must reject the fifth, otherwise the declaration means nothing.
	strict, err := reg.ValidateProperty(fieldtype.Number, map[string]any{"max_digits": 4})
	if err != nil {
		t.Fatalf("max_digits property: %v", err)
	}
	if _, err := reg.NormalizeValue(fieldtype.Number, fieldtype.ValueContext{Property: strict}, "1234"); err != nil {
		t.Fatalf("four digits must fit a four-digit field: %v", err)
	}
	if _, err := reg.NormalizeValue(fieldtype.Number, fieldtype.ValueContext{Property: strict}, "12345"); err == nil {
		t.Fatal("a fifth digit must be rejected by a four-digit field")
	}
	// The cap bounds digits, not scale: a long fraction is the other way to
	// overflow the same numeric cast.
	if _, err := reg.NormalizeValue(fieldtype.Number, ctx, "0."+strings.Repeat("1", 39)); err == nil {
		t.Fatal("a 39-digit fraction must be rejected")
	}
}
