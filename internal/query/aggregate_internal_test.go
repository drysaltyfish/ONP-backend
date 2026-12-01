package query

import (
	"errors"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/oklog/ulid/v2"
)

// TestAggregateStatementKeepsValuesParameterized pins the shape of the compiled
// aggregate: the row predicate and the caller filter are ANDed on, every value
// reaches PostgreSQL as a parameter and the only literals are the stored field
// IDs.
func TestAggregateStatementKeepsValuesParameterized(t *testing.T) {
	stage := ulid.Make().String()
	amount := ulid.Make().String()
	label := ulid.Make().String()
	cat := newTestCatalog([]data.Field{
		{ID: stage, Type: fieldtype.SingleSelect},
		{ID: amount, Type: fieldtype.Number},
		{ID: label, Type: fieldtype.Text},
	})
	plan, err := cat.compileAggregate(AggregateRequest{
		GroupBy: []string{stage},
		Metrics: []Metric{{Fn: "count"}, {Field: amount, Fn: "sum"}},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	scope, err := cat.scopeClause(
		map[string]any{"field": label, "op": "eq", "value": "caller-value"},
		map[string]any{"field": label, "op": "eq", "value": "predicate-value"},
	)
	if err != nil {
		t.Fatalf("scope: %v", err)
	}
	if len(scope.args) != 2 {
		t.Fatalf("scope args = %v, want the filter and the predicate value", scope.args)
	}
	where := "table_id = $1 AND tenant_id = $2 AND deleted_at IS NULL AND " + rebase(scope.sql, 2)
	statement := aggregateStatement(plan, where, 2+len(scope.args))

	if !strings.Contains(statement, " GROUP BY (data->'"+stage+"')") {
		t.Fatalf("statement lost the GROUP BY: %s", statement)
	}
	if !strings.Contains(statement, "count(*)") || !strings.Contains(statement, "(sum((data->>'"+amount+"')::numeric))::text") {
		t.Fatalf("statement lost a metric: %s", statement)
	}
	// The filter and the predicate each own their parameter: joining two
	// fragments that both number from $1 must not make them share a value.
	if strings.Contains(statement, "($3) AND") || strings.Count(statement, "= $3") != 1 || strings.Count(statement, "= $4") != 1 {
		t.Fatalf("the filter and the predicate must keep distinct parameters: %s", statement)
	}
	if strings.Contains(statement, "caller-value") || strings.Contains(statement, "predicate-value") {
		t.Fatalf("a value reached the statement as a literal: %s", statement)
	}
	if strings.Count(statement, "data->'"+stage+"'") != 3 {
		// The select, the group and the order reuse the same expression.
		t.Fatalf("unexpected group field literal count: %s", statement)
	}
	if !strings.HasSuffix(statement, " LIMIT $5") {
		t.Fatalf("the limit must be the last parameter: %s", statement)
	}
	if strings.Count(statement, "=") < 2 {
		t.Fatalf("the row predicate must be ANDed onto the filter: %s", statement)
	}
}

// TestAggregateCompileRefusesLookupAndFormula pins the field types the aggregate
// path refuses: lookup and formula are computed columns, so neither a group
// dimension nor a metric may reference them.
func TestAggregateCompileRefusesLookupAndFormula(t *testing.T) {
	lookup := ulid.Make().String()
	formula := ulid.Make().String()
	amount := ulid.Make().String()
	cat := newTestCatalog([]data.Field{
		{ID: lookup, Type: fieldtype.Type("lookup")},
		{ID: formula, Type: fieldtype.Type("formula")},
		{ID: amount, Type: fieldtype.Number},
	})
	for _, req := range []AggregateRequest{
		{GroupBy: []string{lookup}, Metrics: []Metric{{Fn: "count"}}},
		{GroupBy: []string{formula}, Metrics: []Metric{{Fn: "count"}}},
		{Metrics: []Metric{{Field: formula, Fn: "sum"}}},
		{Metrics: []Metric{{Field: lookup, Fn: "count"}}},
	} {
		_, err := cat.compileAggregate(req)
		if err == nil {
			t.Fatalf("compiled a computed column: %+v", req)
		}
		if !strings.Contains(err.Error(), "validation.aggregate_not_supported") {
			t.Fatalf("error = %v, want validation.aggregate_not_supported", err)
		}
	}
}

// TestAggregateScopeTreatsAnUnevaluablePredicateAsNoRows pins the shared
// position of the read paths: a predicate this compiler cannot evaluate denies
// every row instead of widening the scope.
func TestAggregateScopeTreatsAnUnevaluablePredicateAsNoRows(t *testing.T) {
	stage := ulid.Make().String()
	cat := newTestCatalog([]data.Field{{ID: stage, Type: fieldtype.SingleSelect}})
	_, err := cat.scopeClause(nil, map[string]any{"field": ulid.Make().String(), "op": "eq", "value": "x"})
	if !errors.Is(err, errPredicateUnevaluable) {
		t.Fatalf("scope error = %v, want errPredicateUnevaluable", err)
	}
}
