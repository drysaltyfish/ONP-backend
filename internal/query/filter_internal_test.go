package query

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// fid builds a syntactically valid 26 character ULID for fixtures.
func fid(n int) string { return fmt.Sprintf("01HX%019d%03d", 0, n) }

// testFields is the field catalogue the pure compilation tests compile
// against: one field per M1 type plus the two system user fields.
func testFields() []data.Field {
	options := []fieldtype.Option{{ID: "opt-red", Name: "Red"}, {ID: "opt-blue", Name: "Blue"}}
	return []data.Field{
		{ID: fid(1), Name: "title", Type: fieldtype.Text, Property: map[string]any{}},
		{ID: fid(2), Name: "score", Type: fieldtype.Number, Property: map[string]any{"precision": 2}},
		{ID: fid(3), Name: "due", Type: fieldtype.Date, Property: map[string]any{"format": "date"}},
		{ID: fid(4), Name: "at", Type: fieldtype.Date, Property: map[string]any{"format": "datetime"}},
		{ID: fid(5), Name: "state", Type: fieldtype.SingleSelect, Options: options},
		{ID: fid(6), Name: "tags", Type: fieldtype.MultiSelect, Options: options},
		{ID: fid(7), Name: "done", Type: fieldtype.Checkbox},
		{ID: fid(8), Name: "owner", Type: fieldtype.User, Property: map[string]any{"multiple": false}},
		{ID: fid(9), Name: "watchers", Type: fieldtype.User, Property: map[string]any{"multiple": true}},
		{ID: fid(10), Name: "phone", Type: fieldtype.Phone},
		{ID: fid(11), Name: "site", Type: fieldtype.URL},
		{ID: fid(12), Name: "seq", Type: fieldtype.AutoNumber},
		{ID: fid(13), Name: "created", Type: fieldtype.CreatedTime, System: true},
		{ID: fid(14), Name: "creator", Type: fieldtype.CreatedBy, System: true},
		{ID: fid(15), Name: "updated", Type: fieldtype.UpdatedTime, System: true},
		{ID: fid(16), Name: "editor", Type: fieldtype.UpdatedBy, System: true},
	}
}

func testCatalog() *catalog { return newTestCatalog(testFields()) }

// newTestCatalog builds a catalogue with the M1 declarations. The unit tests
// compile filters and predicates, so the production registry is irrelevant:
// the declarations they need are the fourteen M1 types.
func newTestCatalog(fields []data.Field) *catalog { return newCatalog(fields, fieldtype.M1()) }

// decodeFilter turns a JSON literal into the decoded AST a request carries.
func decodeFilter(t *testing.T, raw string) map[string]any {
	t.Helper()
	var node map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&node); err != nil {
		t.Fatalf("decode filter %s: %v", raw, err)
	}
	return node
}

func assertAPIError(t *testing.T, err error, status int, code string) *errs.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %d %s, got no error", status, code)
	}
	typed, ok := errs.As(err)
	if !ok {
		t.Fatalf("expected a typed error, got %v", err)
	}
	if typed.Status != status || typed.Code != code {
		t.Fatalf("error = %d %s (%v), want %d %s", typed.Status, typed.Code, typed.Message, status, code)
	}
	return typed
}

// TestFilterValidateAcceptsEveryMatrixOperator walks the documented operator
// matrix: every type accepts exactly the operators of its row.
func TestFilterValidateAcceptsEveryMatrixOperator(t *testing.T) {
	cat := testCatalog()
	for _, field := range testFields() {
		accepted := append([]string(nil), fieldtype.OperatorsByType[field.Type]...)
		if field.Type == fieldtype.CreatedBy || field.Type == fieldtype.UpdatedBy {
			accepted = append(accepted, fieldtype.OpHasMember)
		}
		for _, op := range accepted {
			node := map[string]any{"field": field.ID, "op": op}
			if value, ok := sampleValue(field, op); ok {
				node["value"] = value
			}
			if _, err := cat.compileFilter(node, compileOptions{}); err != nil {
				t.Fatalf("%s %s must be accepted: %v", field.Type, op, err)
			}
		}
		for _, op := range []string{fieldtype.OpContains, fieldtype.OpBetween, fieldtype.OpHasAll, fieldtype.OpGt} {
			if containsString(fieldtype.OperatorsByType[field.Type], op) {
				continue
			}
			node := map[string]any{"field": field.ID, "op": op, "value": sampleFor(field, op)}
			_, err := cat.compileFilter(node, compileOptions{})
			assertAPIError(t, err, 422, "validation.operator_not_supported")
		}
	}
}

// sampleValue builds a legal value for one operator of one type.
func sampleValue(field data.Field, op string) (any, bool) {
	switch op {
	case fieldtype.OpIsEmpty, fieldtype.OpIsNotEmpty:
		return nil, false
	case fieldtype.OpBetween:
		if numericType(field.Type) {
			return []any{json.Number("1"), json.Number("10")}, true
		}
		return []any{"2025-01-01", "2025-12-31"}, true
	case fieldtype.OpHasAny, fieldtype.OpHasAll:
		if field.Type == fieldtype.MultiSelect {
			return []any{"opt-red", "Blue"}, true
		}
		return []any{"01HX0000000000000000000099"}, true
	default:
		return sampleFor(field, op), true
	}
}

func sampleFor(field data.Field, op string) any {
	switch {
	case field.Type == fieldtype.MultiSelect:
		return "Red"
	case numericType(field.Type):
		return json.Number("1.10")
	case field.Type == fieldtype.Date:
		return "2025-05-01"
	case field.Type == fieldtype.CreatedTime || field.Type == fieldtype.UpdatedTime:
		return "2025-05-01T09:00:00Z"
	case field.Type == fieldtype.SingleSelect:
		return "Red"
	case field.Type == fieldtype.Checkbox:
		return true
	case field.Type == fieldtype.User || field.Type == fieldtype.CreatedBy || field.Type == fieldtype.UpdatedBy:
		return "01HX0000000000000000000099"
	default:
		return "needle"
	}
}

func numericType(t fieldtype.Type) bool {
	return t == fieldtype.Number || t == fieldtype.AutoNumber
}

// TestFilterValidateRejectsMalformedNodes pins the AST shape rules: groups
// need children, not takes one, leaves need a field and an op.
func TestFilterValidateRejectsMalformedNodes(t *testing.T) {
	cat := testCatalog()
	cases := map[string]string{
		"empty and":     `{"and": []}`,
		"empty or":      `{"or": []}`,
		"not with two":  fmt.Sprintf(`{"not": [{"field": %q, "op": "eq", "value": "a"}, {"field": %q, "op": "eq", "value": "b"}]}`, fid(1), fid(1)),
		"leaf no op":    fmt.Sprintf(`{"field": %q}`, fid(1)),
		"leaf no field": `{"op": "eq", "value": "a"}`,
		"unknown key":   fmt.Sprintf(`{"field": %q, "op": "eq", "value": "a", "having": "x"}`, fid(1)),
		"both and/or":   fmt.Sprintf(`{"and": [{"field": %q, "op": "eq", "value": "a"}], "or": []}`, fid(1)),
		"empty node":    `{}`,
	}
	for name, raw := range cases {
		_, err := cat.compileFilter(decodeFilter(t, raw), compileOptions{})
		if err == nil {
			t.Fatalf("%s must be rejected", name)
		}
		typed, _ := errs.As(err)
		if typed == nil || typed.Status != 422 {
			t.Fatalf("%s: error = %v, want 422", name, err)
		}
	}
}

// TestFilterValidateRejectsBadFieldFormat keeps a malformed field ID a
// validation failure; only well formed IDs can name a field at all.
func TestFilterValidateRejectsBadFieldFormat(t *testing.T) {
	cat := testCatalog()
	for _, fieldID := range []string{"", "f1", "01HX00000000000000000000I1", "01HX0000000000000000000001 OR 1=1", "a'; DROP TABLE records; --"} {
		node := map[string]any{"field": fieldID, "op": "eq", "value": "x"}
		_, err := cat.compileFilter(node, compileOptions{})
		assertAPIError(t, err, 422, "validation.invalid")
	}
}

// TestFilterRejectsUnknownAndUnreadableFieldInTheSameWay hides existence: both
// an absent field and a field the caller may not read answer 403 field.forbidden.
func TestFilterRejectsUnknownAndUnreadableFieldInTheSameWay(t *testing.T) {
	cat := testCatalog()
	unknown := map[string]any{"field": fid(99), "op": "eq", "value": "x"}
	_, unknownErr := cat.compileFilter(unknown, compileOptions{enforceReadable: true})
	assertAPIError(t, unknownErr, 403, "field.forbidden")

	limited := newTestCatalog(testFields())
	limited.readable = map[string]struct{}{fid(2): {}}
	forbidden := map[string]any{"field": fid(1), "op": "eq", "value": "x"}
	_, err := limited.compileFilter(forbidden, compileOptions{enforceReadable: true})
	typed := assertAPIError(t, err, 403, "field.forbidden")
	fields, _ := typed.Details["fields"].([]string)
	if len(fields) != 1 || fields[0] != fid(1) {
		t.Fatalf("details.fields = %v", typed.Details["fields"])
	}
	// The row predicate is compiled without the readable check: a predicate on
	// a field the caller cannot read still scopes the rows, while an absent
	// field stays forbidden in both modes.
	if _, err := limited.compileFilter(forbidden, compileOptions{}); err != nil {
		t.Fatalf("predicate compilation must not enforce readability: %v", err)
	}
	_, errUnknownPredicate := limited.compileFilter(unknown, compileOptions{})
	assertAPIError(t, errUnknownPredicate, 403, "field.forbidden")
}

// TestFilterLimitsDepthAndNodes pins depth <= 5 and nodes <= 100.
func TestFilterLimitsDepthAndNodes(t *testing.T) {
	cat := testCatalog()
	leaf := fmt.Sprintf(`{"field": %q, "op": "eq", "value": "a"}`, fid(1))
	for depth := 1; depth <= 5; depth++ {
		raw := leaf
		for i := 1; i < depth; i++ {
			raw = `{"not": ` + raw + `}`
		}
		if _, err := cat.compileFilter(decodeFilter(t, raw), compileOptions{}); err != nil {
			t.Fatalf("depth %d must be accepted: %v", depth, err)
		}
	}
	tooDeep := leaf
	for i := 0; i < 5; i++ {
		tooDeep = `{"not": ` + tooDeep + `}`
	}
	_, deepErr := cat.compileFilter(decodeFilter(t, tooDeep), compileOptions{})
	assertAPIError(t, deepErr, 422, "validation.invalid")

	build := func(n int) string {
		parts := make([]string, 0, n)
		for i := 0; i < n; i++ {
			parts = append(parts, leaf)
		}
		return `{"and": [` + strings.Join(parts, ",") + `]}`
	}
	if _, err := cat.compileFilter(decodeFilter(t, build(99)), compileOptions{}); err != nil {
		t.Fatalf("100 nodes must be accepted: %v", err)
	}
	_, hugeErr := cat.compileFilter(decodeFilter(t, build(100)), compileOptions{})
	assertAPIError(t, hugeErr, 422, "validation.invalid")
}

// TestFilterNormalizesValues pins the value semantics of the compiler: numbers
// compare numerically, dates are canonicalized, select options unify to IDs and
// booleans stay booleans.
func TestFilterNormalizesValues(t *testing.T) {
	cat := testCatalog()

	clause, err := cat.compileFilter(decodeFilter(t, fmt.Sprintf(`{"field": %q, "op": "eq", "value": 1.10}`, fid(2))), compileOptions{})
	if err != nil {
		t.Fatalf("number eq: %v", err)
	}
	if len(clause.args) != 1 || clause.args[0] != "1.1" {
		t.Fatalf("number argument = %v, want the canonical 1.1", clause.args)
	}
	clause, err = cat.compileFilter(decodeFilter(t, fmt.Sprintf(`{"field": %q, "op": "eq", "value": "1.10"}`, fid(2))), compileOptions{})
	if err != nil || clause.args[0] != "1.1" {
		t.Fatalf("numeric string argument = %v, %v", clause.args, err)
	}

	clause, err = cat.compileFilter(decodeFilter(t, fmt.Sprintf(`{"field": %q, "op": "eq", "value": "2025-05-01T00:00:00Z"}`, fid(3))), compileOptions{})
	if err != nil || clause.args[0] != "2025-05-01" {
		t.Fatalf("date argument = %v, %v", clause.args, err)
	}

	clause, err = cat.compileFilter(decodeFilter(t, fmt.Sprintf(`{"field": %q, "op": "eq", "value": "Red"}`, fid(5))), compileOptions{})
	if err != nil || clause.args[0] != "opt-red" {
		t.Fatalf("option name argument = %v, %v", clause.args, err)
	}

	clause, err = cat.compileFilter(decodeFilter(t, fmt.Sprintf(`{"field": %q, "op": "eq", "value": true}`, fid(7))), compileOptions{})
	if err != nil || clause.args[0] != true {
		t.Fatalf("checkbox argument = %v, %v", clause.args, err)
	}

	for _, raw := range []string{
		fmt.Sprintf(`{"field": %q, "op": "eq", "value": "not-a-number"}`, fid(2)),
		fmt.Sprintf(`{"field": %q, "op": "eq", "value": "not-a-date"}`, fid(3)),
		fmt.Sprintf(`{"field": %q, "op": "eq", "value": true}`, fid(1)),
		fmt.Sprintf(`{"field": %q, "op": "eq", "value": "nope"}`, fid(5)),
		fmt.Sprintf(`{"field": %q, "op": "between", "value": [1, 2, 3]}`, fid(2)),
		fmt.Sprintf(`{"field": %q, "op": "is_empty", "value": "x"}`, fid(1)),
		fmt.Sprintf(`{"field": %q, "op": "eq", "value": "x"}`, fid(7)),
	} {
		_, err := cat.compileFilter(decodeFilter(t, raw), compileOptions{})
		if err == nil {
			t.Fatalf("%s must be rejected", raw)
		}
		typed, _ := errs.As(err)
		if typed == nil || typed.Status != 422 {
			t.Fatalf("%s: error = %v, want 422", raw, err)
		}
	}
}

// TestFilterCompilesParameterizedSQL asserts the compiled fragment carries the
// field as a JSON path and every user value as a parameter.
func TestFilterCompilesParameterizedSQL(t *testing.T) {
	cat := testCatalog()
	needle := "Needle%_; DROP TABLE records --"
	clause, err := cat.compileFilter(decodeFilter(t, fmt.Sprintf(`{"field": %q, "op": "contains", "value": %q}`, fid(1), needle)), compileOptions{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !strings.Contains(clause.sql, "data->>"+quoteField(fid(1))) {
		t.Fatalf("fragment must read the field JSON path: %s", clause.sql)
	}
	if strings.Contains(clause.sql, needle) || strings.Contains(clause.sql, "DROP") {
		t.Fatalf("fragment must not embed the value: %s", clause.sql)
	}
	if len(clause.args) != 1 || clause.args[0] != needle {
		t.Fatalf("arguments = %v", clause.args)
	}
	if !strings.Contains(clause.sql, "$1") {
		t.Fatalf("fragment must reference the parameter: %s", clause.sql)
	}

	clause, err = cat.compileFilter(decodeFilter(t, fmt.Sprintf(`{"field": %q, "op": "is_empty"}`, fid(1))), compileOptions{})
	if err != nil || len(clause.args) != 0 {
		t.Fatalf("is_empty = %s %v %v", clause.sql, clause.args, err)
	}
	if !strings.Contains(clause.sql, "jsonb_array_length") {
		t.Fatalf("is_empty must cover empty arrays: %s", clause.sql)
	}

	clause, err = cat.compileFilter(decodeFilter(t, fmt.Sprintf(`{"field": %q, "op": "has_any", "value": ["opt-red", "Blue"]}`, fid(6))), compileOptions{})
	if err != nil {
		t.Fatalf("has_any: %v", err)
	}
	values, ok := clause.args[0].([]string)
	if !ok || len(values) != 2 || values[1] != "opt-blue" {
		t.Fatalf("has_any arguments = %#v", clause.args)
	}
	if !strings.Contains(clause.sql, "?|") {
		t.Fatalf("has_any must use the jsonb containment operator: %s", clause.sql)
	}
}

// TestFilterCompilesLogicalGroups checks the fragment shape of and/or/not:
// children are parenthesized and the not node negates one child.
func TestFilterCompilesLogicalGroups(t *testing.T) {
	cat := testCatalog()
	raw := fmt.Sprintf(`{"and": [{"field": %q, "op": "eq", "value": "a"}, {"or": [{"field": %q, "op": "eq", "value": 1}, {"not": {"field": %q, "op": "eq", "value": true}}]}]}`,
		fid(1), fid(2), fid(7))
	clause, err := cat.compileFilter(decodeFilter(t, raw), compileOptions{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if len(clause.args) != 3 {
		t.Fatalf("arguments = %v", clause.args)
	}
	if !strings.Contains(clause.sql, " AND ") || !strings.Contains(clause.sql, " OR ") || !strings.Contains(clause.sql, "NOT ") {
		t.Fatalf("fragment = %s", clause.sql)
	}
	assertBalanced(t, clause.sql)
}

func assertBalanced(t *testing.T, sql string) {
	t.Helper()
	depth := 0
	for _, r := range sql {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				t.Fatalf("unbalanced fragment: %s", sql)
			}
		}
	}
	if depth != 0 {
		t.Fatalf("unbalanced fragment: %s", sql)
	}
}
