package query_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/records"
)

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
