package query_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/records"
)

// parityCase is one row of the differential matrix: a single leaf filter that
// both engines must answer with the same rows.
type parityCase struct {
	name   string
	filter map[string]any
}

// semanticFields lists the active fields of the semantics fixture through the
// same seam the record read uses, so the in-process matcher receives the exact
// declarations the SQL compiler compiled against.
func semanticFields(t *testing.T, h *harness, sf semanticFixture) []data.Field {
	t.Helper()
	fields, err := h.data.ListFields(h.ctx(sf.tenant, sf.owner), sf.table)
	if err != nil {
		t.Fatalf("list fields: %v", err)
	}
	return fields
}

// inProcessIDs runs one filter through the write-side interpreter, in the same
// creation order the SQL page returns.
func inProcessIDs(registry *fieldtype.Registry, fields []data.Field, sf semanticFixture, filter map[string]any) []string {
	out := make([]string, 0, len(sf.rows))
	for _, row := range sf.rows {
		if records.MatchesPredicate(registry, fields, row.data, filter) {
			out = append(out, row.id)
		}
	}
	return out
}

// TestRowPredicateSemanticsAgreeAcrossEngines is the differential case of
// ticket 09: the same predicate, evaluated by the SQL compiler and by the
// in-process interpreter, selects the same rows.
//
// The matrix is generated from the registry operator whitelist of every field
// type, so adding an operator to a type (or a type to the fixture) without an
// operand fixture fails here instead of shipping one engine narrower than the
// other. The two adapters share one semantics table; this test is what makes a
// table row that one adapter forgot visible.
func TestRowPredicateSemanticsAgreeAcrossEngines(t *testing.T) {
	h := newHarness(t)
	sf := newSemanticFixture(t, h)
	registry := fieldtype.M1()
	fields := semanticFields(t, h, sf)
	cases := parityCases(t, registry, fields, sf)
	if len(cases) == 0 {
		t.Fatal("the differential matrix is empty")
	}
	for _, tc := range cases {
		sqlIDs := queryIDs(t, h, sf, tc.filter)
		procIDs := inProcessIDs(registry, fields, sf, tc.filter)
		if !sameIDs(sqlIDs, procIDs) {
			t.Fatalf("%s: SQL returned %v, the in-process matcher %v%s (filter %v)",
				tc.name, sqlIDs, procIDs, divergence(sqlIDs, procIDs), tc.filter)
		}
	}
}

// divergence names the direction of a mismatch: the whole point of the
// differential case is not "they differ" but which engine was wider. Before the
// shared semantics table the in-process adapter was the narrower one on every
// case the pins below name, which denied writes the read path showed.
func divergence(sqlIDs, procIDs []string) string {
	switch {
	case len(procIDs) > len(sqlIDs):
		return " (the in-process matcher is wider)"
	case len(sqlIDs) > len(procIDs):
		return " (SQL is wider)"
	default:
		return " (both sides differ)"
	}
}

// parityCases builds one case per (field type, declared operator) pair plus the
// semantics the review called out explicitly.
func parityCases(t *testing.T, registry *fieldtype.Registry, fields []data.Field, sf semanticFixture) []parityCase {
	t.Helper()
	out := make([]parityCase, 0, len(fields)*len(fieldtype.OpSet)+8)
	covered := make(map[string]bool, len(fieldtype.OpSet))
	for _, field := range fields {
		ops := registry.Operators(field.Type)
		if len(ops) == 0 {
			t.Fatalf("field %s has type %s without declared operators", field.ID, field.Type)
		}
		if field.Type == fieldtype.CreatedBy || field.Type == fieldtype.UpdatedBy {
			// docs/queries.md treats the system user fields as person fields:
			// membership is accepted even though the declared matrix omits it.
			ops = append(append([]string(nil), ops...), fieldtype.OpHasMember)
		}
		for _, op := range ops {
			covered[op] = true
			out = append(out, parityCase{
				name:   fmt.Sprintf("%s %q %s", field.Type, field.Name, op),
				filter: leaf(field.ID, op, parityOperand(t, registry, field, op, sf)),
			})
		}
	}
	// The matrix must exercise the whole documented vocabulary: an operator the
	// registry declares nowhere is a hole in the differential case, not a
	// feature nobody wants.
	for _, op := range fieldtype.OpSet {
		if !covered[op] {
			t.Fatalf("operator %s is declared by no field type of the differential matrix", op)
		}
	}
	// The documented semantics of docs/queries.md that are not a
	// (field type, operator) pair of the matrix.
	title := sf.byName["title"]
	number := sf.byName["n"]
	mixed := sf.byName["m"]
	multi := sf.fields[mixed]
	out = append(out,
		parityCase{
			name:   "text contains folds case",
			filter: leaf(title, fieldtype.OpContains, "ALPHA"),
		},
		parityCase{
			name:   "text eq treats an empty string as a value",
			filter: leaf(title, fieldtype.OpEq, ""),
		},
		parityCase{
			name:   "number between accepts the from/to object",
			filter: leaf(number, fieldtype.OpBetween, map[string]any{"from": 1, "to": 10}),
		},
		parityCase{
			name:   "membership resolves an option name",
			filter: leaf(mixed, fieldtype.OpHasAny, []any{multi.options[0].Name}),
		},
	)
	return out
}

// parityOperand is the comparison value of one matrix row. It states the
// documented shape each operator takes, independently of either adapter: a
// missing entry fails the test rather than silently skipping an operator.
func parityOperand(t *testing.T, registry *fieldtype.Registry, field data.Field, op string, sf semanticFixture) any {
	t.Helper()
	kind := registry.Kind(field.Type)
	if op == fieldtype.OpIsEmpty || op == fieldtype.OpIsNotEmpty {
		return nil
	}
	switch kind {
	case fieldtype.KindText:
		switch op {
		case fieldtype.OpEq:
			return parityTextOperand(field.Type, true)
		case fieldtype.OpNeq:
			return parityTextOperand(field.Type, false)
		case fieldtype.OpContains, fieldtype.OpStartsWith, fieldtype.OpEndsWith:
			return parityTextNeedle(field.Type, op)
		}
	case fieldtype.KindDecimal, fieldtype.KindInteger:
		switch op {
		case fieldtype.OpEq, fieldtype.OpGt, fieldtype.OpGte, fieldtype.OpLt, fieldtype.OpLte:
			return 3
		case fieldtype.OpNeq:
			return 1
		case fieldtype.OpBetween:
			return []any{1, 10}
		}
	case fieldtype.KindDate, fieldtype.KindTimestamp:
		switch op {
		case fieldtype.OpEq, fieldtype.OpGte, fieldtype.OpLte:
			return "2025-05-01"
		case fieldtype.OpNeq, fieldtype.OpGt:
			return "2025-01-01"
		case fieldtype.OpLt:
			return "2026-01-01"
		case fieldtype.OpBetween:
			return []any{"2025-01-01", "2025-12-31"}
		}
	case fieldtype.KindOptionID:
		switch op {
		case fieldtype.OpEq, fieldtype.OpNeq:
			return "Red"
		}
	case fieldtype.KindOptionIDs, fieldtype.KindLinkIDs:
		switch op {
		case fieldtype.OpHasMember, fieldtype.OpHasAny:
			return "opt-red"
		case fieldtype.OpHasAll:
			return []any{"opt-red"}
		case fieldtype.OpEq, fieldtype.OpNeq:
			return "opt-red"
		}
	case fieldtype.KindBool:
		switch op {
		case fieldtype.OpEq, fieldtype.OpNeq:
			return true
		}
	case fieldtype.KindUserID, fieldtype.KindUserIDs:
		switch op {
		case fieldtype.OpEq, fieldtype.OpNeq:
			return sf.alice
		case fieldtype.OpHasMember:
			return sf.bob
		case fieldtype.OpHasAny:
			return []any{sf.alice, sf.bob}
		}
	case fieldtype.KindLinkID:
		switch op {
		case fieldtype.OpEq, fieldtype.OpNeq:
			return "01J0LINK00000000000000000"
		}
	}
	t.Fatalf("no operand fixture for %s %s: extend parityOperand", field.Type, op)
	return nil
}

// parityTextOperand is the comparison value of the text family. The fixture
// rows cover an exact cell, a lower-case variant, an empty string and a
// missing key, so eq an neq both exercise the value-not-empty rule.
func parityTextOperand(fieldType fieldtype.Type, equal bool) any {
	switch fieldType {
	case fieldtype.Phone:
		if equal {
			return "+8613800000002"
		}
		return "+8613800000001"
	case fieldtype.URL:
		if equal {
			return "https://example.test/b"
		}
		return "https://example.test/a"
	default:
		if equal {
			return "Alpha"
		}
		return "beta"
	}
}

// parityTextNeedle is the needle of one text search operator.
func parityTextNeedle(fieldType fieldtype.Type, op string) any {
	switch fieldType {
	case fieldtype.Phone:
		switch op {
		case fieldtype.OpContains:
			return "0002"
		case fieldtype.OpStartsWith:
			return "+861"
		default:
			return "0002"
		}
	case fieldtype.URL:
		switch op {
		case fieldtype.OpContains:
			return "example.test"
		case fieldtype.OpStartsWith:
			return "HTTPS://"
		default:
			return "/B"
		}
	default:
		switch op {
		case fieldtype.OpContains:
			return "LPH"
		case fieldtype.OpStartsWith:
			return "AL"
		default:
			return "TA"
		}
	}
}

// TestRowPredicateSemanticsPinsTheInProcessAdapter states the documented
// semantics literally for the write-side interpreter, so the differential case
// cannot pass by both engines sharing the same mistake.
//
// The three cases below are the ones the review found divergent. The direction
// was always the same: the in-process adapter was NARROWER than SQL (a
// case-sensitive search, a lexicographic integer compare and an empty string
// treated as absent), so a stored row predicate denied rows the read path
// showed. Both engines are now pinned to docs/queries.md instead of to each
// other.
func TestRowPredicateSemanticsPinsTheInProcessAdapter(t *testing.T) {
	h := newHarness(t)
	sf := newSemanticFixture(t, h)
	registry := fieldtype.M1()
	fields := semanticFields(t, h, sf)
	r := func(index int) string { return sf.rows[index].id }
	title := sf.byName["title"]
	number := sf.byName["no"]

	tests := []struct {
		name   string
		filter map[string]any
		want   []string
	}{
		{
			// docs/queries.md: contains/starts_with/ends_with do not fold case
			// only on the SQL side.
			"text search folds case",
			leaf(title, fieldtype.OpContains, "ALPHA"),
			[]string{r(0), r(2)},
		},
		{
			// An empty string is a value, not an empty cell: only a missing
			// key or a JSON null fails a comparison.
			"empty string is a comparable value",
			leaf(title, fieldtype.OpEq, ""),
			[]string{r(3)},
		},
		{
			// An auto number is an integer: rows 0..6 carry 1..7, so every
			// row is below 10. A lexicographic compare would keep only "1".
			"auto number compares numerically",
			leaf(number, fieldtype.OpLt, 10),
			[]string{r(0), r(1), r(2), r(3), r(4), r(5), r(6)},
		},
	}
	for _, tc := range tests {
		got := inProcessIDs(registry, fields, sf, tc.filter)
		if !sameIDs(got, tc.want) {
			t.Fatalf("%s: in-process matcher returned %v, want %v", tc.name, got, tc.want)
		}
	}
}

// rowScopeIDs runs one compiled row-scope fragment in the statement shape the
// table-level restore uses (outer relation records, the caller's arguments at
// $1 and $2) and returns the selected IDs.
func rowScopeIDs(t *testing.T, h *harness, tenantID, tableID string, clause records.ScopeClause) []string {
	t.Helper()
	statement := "SELECT id FROM records WHERE tenant_id=$1 AND table_id=$2 AND deleted_at IS NULL"
	args := []any{tenantID, tableID}
	if clause.SQL != "" {
		statement += " AND " + clause.SQL
		args = append(args, clause.Args...)
	}
	statement += " ORDER BY id"
	rows, err := h.pool.Query(context.Background(), statement, args...)
	if err != nil {
		t.Fatalf("run the row scope fragment: %v", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan record id: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("run the row scope fragment: %v", err)
	}
	return ids
}

// TestRowScopeClauseAgreesWithTheInProcessMatcher extends the differential matrix
// of ticket 09 to the port ADR-0016 adds: the block the table-level restore ANDs
// into its read selects exactly the rows the in-process interpreter accepts for
// the same predicate.
func TestRowScopeClauseAgreesWithTheInProcessMatcher(t *testing.T) {
	h := newHarness(t)
	sf := newSemanticFixture(t, h)
	registry := fieldtype.M1()
	fields := semanticFields(t, h, sf)
	ctx := h.ctx(sf.tenant, sf.owner)
	scope, err := h.records.ReadScope(ctx, sf.table)
	if err != nil {
		t.Fatalf("read scope: %v", err)
	}
	cases := parityCases(t, registry, fields, sf)
	if len(cases) == 0 {
		t.Fatal("the differential matrix is empty")
	}
	for _, tc := range cases {
		scoped := scope
		scoped.Desc.RowPredicate = tc.filter
		clause, err := h.query.RowScopeClause(ctx, scoped, 3)
		if err != nil {
			t.Fatalf("%s: RowScopeClause: %v", tc.name, err)
		}
		sqlIDs := rowScopeIDs(t, h, sf.tenant, sf.table, clause)
		procIDs := inProcessIDs(registry, fields, sf, tc.filter)
		if !sameIDs(sqlIDs, procIDs) {
			t.Fatalf("%s: the row scope clause selected %v, the in-process matcher %v (filter %v)",
				tc.name, sqlIDs, procIDs, tc.filter)
		}
	}
}

// TestRowScopeClauseSelectsTheRowsTheListPageReturns is the consistency case of
// ADR-0016 decision 2: the fragment the restore reads its rows with selects the
// same rows the list page shows to the same caller, for the same predicate and
// the same field catalogue.
func TestRowScopeClauseSelectsTheRowsTheListPageReturns(t *testing.T) {
	h := newHarness(t)
	sf := newSemanticFixture(t, h)
	scoped := h.user(sf.tenant, "scoped-"+testIDs.New())
	predicate := leaf(sf.byName["n"], fieldtype.OpGte, 0)
	h.scopedRole(sf.tenant, sf.owner, sf.app, sf.table, scoped,
		map[string][]string{"record": {"read"}}, predicate, nil)

	ctx := h.ctx(sf.tenant, scoped)
	scope, err := h.records.ReadScope(ctx, sf.table)
	if err != nil {
		t.Fatalf("read scope: %v", err)
	}
	clause, err := h.query.RowScopeClause(ctx, scope, 3)
	if err != nil {
		t.Fatalf("RowScopeClause: %v", err)
	}
	if clause.SQL == "" {
		t.Fatal("a stored row predicate must compile to a fragment")
	}
	sqlIDs := rowScopeIDs(t, h, sf.tenant, sf.table, clause)
	res := h.queryRecords(sf.table, sf.tenant, scoped, map[string]any{"limit": 100})
	if res.status != http.StatusOK {
		t.Fatalf("list status = %d body %s", res.status, res.raw)
	}
	pageIDs := recordIDs(res)
	if len(pageIDs) == 0 {
		t.Fatalf("the fixture predicate must keep some rows: %s", res.raw)
	}
	if !sameIDs(sqlIDs, pageIDs) {
		t.Fatalf("the row scope clause selected %v, the list page %v", sqlIDs, pageIDs)
	}
}

// TestRowScopeClauseEmptyAndUnevaluableContract pins the two boundary answers of
// the port: no predicate yields no fragment (no AND term), and a predicate the
// compiler cannot evaluate yields FALSE, never every row.
func TestRowScopeClauseEmptyAndUnevaluableContract(t *testing.T) {
	h := newHarness(t)
	sf := newSemanticFixture(t, h)
	ctx := h.ctx(sf.tenant, sf.owner)
	scope, err := h.records.ReadScope(ctx, sf.table)
	if err != nil {
		t.Fatalf("read scope: %v", err)
	}
	empty, err := h.query.RowScopeClause(ctx, scope, 3)
	if err != nil {
		t.Fatalf("RowScopeClause without a predicate: %v", err)
	}
	if empty.SQL != "" || len(empty.Args) != 0 {
		t.Fatalf("an absent predicate compiled to %q with %d args, want no fragment", empty.SQL, len(empty.Args))
	}

	broken := scope
	// contains is not declared for a checkbox, so neither adapter can evaluate
	// the predicate.
	broken.Desc.RowPredicate = leaf(sf.byName["c"], fieldtype.OpContains, "x")
	clause, err := h.query.RowScopeClause(ctx, broken, 3)
	if err != nil {
		t.Fatalf("an unevaluable predicate must not fail the compile: %v", err)
	}
	if clause.SQL != "(FALSE)" {
		t.Fatalf("an unevaluable predicate compiled to %q, want (FALSE)", clause.SQL)
	}
	if ids := rowScopeIDs(t, h, sf.tenant, sf.table, clause); len(ids) != 0 {
		t.Fatalf("an unevaluable predicate kept %d rows: %v", len(ids), ids)
	}
}
