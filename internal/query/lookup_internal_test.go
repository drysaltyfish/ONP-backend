package query

import (
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// lookupFixtureCatalog builds the catalogue of the pure lookup compilation
// tests: a relation field, a lookup that resolves through it, and the resolved
// target metadata the read path would have loaded.
func lookupFixtureCatalog(targetType fieldtype.Type) *catalog {
	relation := fid(20)
	lookup := fid(21)
	target := fid(91)
	predicateField := fid(92)
	fields := append(testFields(),
		data.Field{ID: relation, Name: "customer", Type: fieldtype.Link,
			Property: map[string]any{"target_table_id": fid(90)}},
		data.Field{ID: lookup, Name: "customer name", Type: fieldtype.Lookup,
			Property: map[string]any{"link_field_id": relation, "target_field_id": target}},
	)
	cat := newTestCatalog(fields)
	cat.tableID = fid(80)
	cat.tenantID = fid(81)
	cat.lookups = map[string]lookupTarget{
		lookup: {
			tenantID:    fid(81),
			linkFieldID: relation,
			field:       data.Field{ID: target, Name: "name", Type: targetType, Property: map[string]any{}},
			readable:    true,
			// The target row predicate is the shape scopeClause produces for the
			// source table: one parameterized fragment numbered from $1.
			predicate: clause{sql: "(data->>'" + predicateField + "' = $1)", args: []any{"published"}},
		},
	}
	return cat
}

var (
	lookupTestField  = fid(21)
	lookupRelation   = fid(20)
	lookupTestTarget = fid(91)
	lookupTestTable  = fid(80)
	lookupTestTenant = fid(81)
)

func TestLookupFilterCompilesToAParameterizedExists(t *testing.T) {
	cat := lookupFixtureCatalog(fieldtype.Text)
	compiled, err := cat.compileFilter(
		decodeFilter(t, `{"field":"`+lookupTestField+`","op":"eq","value":"Acme"}`),
		compileOptions{enforceReadable: true})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	for _, want := range []string{
		"EXISTS (SELECT 1 FROM record_links lk JOIN records t",
		"lk.record_id = records.id",
		"lk.deleted_at IS NULL",
		"t.deleted_at IS NULL",
		// The target row predicate is ANDed inside the subquery.
		"data->>'" + fid(92) + "' = $",
	} {
		if !strings.Contains(compiled.sql, want) {
			t.Fatalf("clause %q does not contain %q", compiled.sql, want)
		}
	}
	// No client value reaches the statement as a literal.
	if strings.Contains(compiled.sql, "Acme") || strings.Contains(compiled.sql, "published") {
		t.Fatalf("clause carries a literal value: %q", compiled.sql)
	}
	args := make([]string, 0, len(compiled.args))
	for _, arg := range compiled.args {
		if text, ok := arg.(string); ok {
			args = append(args, text)
		}
	}
	for _, want := range []string{"Acme", "published", lookupTestTable, lookupTestTenant, lookupRelation} {
		found := false
		for _, arg := range args {
			if arg == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("arguments %v do not carry %q", args, want)
		}
	}
}

func TestLookupIsEmptyCompilesToANegatedExists(t *testing.T) {
	cat := lookupFixtureCatalog(fieldtype.Text)
	compiled, err := cat.compileFilter(
		decodeFilter(t, `{"field":"`+lookupTestField+`","op":"is_empty"}`),
		compileOptions{enforceReadable: true})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !strings.HasPrefix(compiled.sql, "(NOT EXISTS (") {
		t.Fatalf("is_empty clause = %q", compiled.sql)
	}
	// An empty target field is not a value: the exists test is the negation of
	// the target field being empty.
	if !strings.Contains(compiled.sql, "NOT (") {
		t.Fatalf("is_empty clause does not test the target field: %q", compiled.sql)
	}
}

func TestLookupFilterFailsClosedWhenTheTargetIsUnobservable(t *testing.T) {
	cat := lookupFixtureCatalog(fieldtype.Text)
	cat.lookups[lookupTestField] = lookupTarget{tenantID: fid(81), linkFieldID: fid(20)}
	compiled, err := cat.compileFilter(
		decodeFilter(t, `{"field":"`+lookupTestField+`","op":"eq","value":"Acme"}`),
		compileOptions{enforceReadable: true})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if compiled.sql != "(FALSE)" {
		t.Fatalf("a comparison on an unobservable target = %q, want (FALSE)", compiled.sql)
	}
	if len(compiled.args) != 0 {
		t.Fatalf("an unobservable target must not probe: %v", compiled.args)
	}

	empty, err := cat.compileFilter(
		decodeFilter(t, `{"field":"`+lookupTestField+`","op":"is_empty"}`),
		compileOptions{enforceReadable: true})
	if err != nil {
		t.Fatalf("compile is_empty: %v", err)
	}
	if empty.sql != "(TRUE)" {
		t.Fatalf("is_empty on an unobservable target = %q, want (TRUE)", empty.sql)
	}
}

func TestLookupFilterNarrowsOperatorsToTheTargetType(t *testing.T) {
	cat := lookupFixtureCatalog(fieldtype.Number)
	_, err := cat.compileFilter(
		decodeFilter(t, `{"field":"`+lookupTestField+`","op":"contains","value":"Acme"}`),
		compileOptions{enforceReadable: true})
	typed := assertAPIError(t, err, 422, "validation.operator_not_supported")
	if typed.Details["field"] != lookupTestField {
		t.Fatalf("details = %v, want the lookup field id", typed.Details)
	}
}

func TestLookupFieldCannotBeSorted(t *testing.T) {
	cat := lookupFixtureCatalog(fieldtype.Text)
	_, err := cat.compileSort([]SortKey{{Field: lookupTestField, Direction: "asc"}})
	typed := assertAPIError(t, err, 422, "validation.sort_not_supported")
	if typed.Details["field"] != lookupTestField {
		t.Fatalf("details = %v", typed.Details)
	}
}

func TestLookupFieldCannotBeAggregated(t *testing.T) {
	cat := lookupFixtureCatalog(fieldtype.Text)
	_, err := cat.compileAggregate(AggregateRequest{
		GroupBy: []string{lookupTestField},
		Metrics: []Metric{{Fn: "count"}},
	})
	assertAPIError(t, err, 422, "validation.aggregate_not_supported")

	_, err = cat.compileAggregate(AggregateRequest{
		Metrics: []Metric{{Field: lookupTestField, Fn: "count"}},
	})
	assertAPIError(t, err, 422, "validation.aggregate_not_supported")
}
