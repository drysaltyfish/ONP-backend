package link_test

import (
	"net/http"
	"testing"
)

// filterFixture builds a source table whose two records reference two different
// target records, plus one record with no reference.
type filterFixture struct {
	linkFixture
	recordA string
	recordB string
	recordC string
	targetA string
	targetB string
}

func newFilterFixture(t *testing.T) (*harness, filterFixture) {
	t.Helper()
	h, base := newLinkFixture(t)
	targetA := base.targetRecord
	targetB := h.titleRecord(base.targetTable, base.tenant, base.admin, "Beta")
	recordA, _ := h.mustCreate(base.sourceTable, base.tenant, base.admin, map[string]any{base.linkField: targetA})["id"].(string)
	recordB, _ := h.mustCreate(base.sourceTable, base.tenant, base.admin, map[string]any{base.linkField: targetB})["id"].(string)
	recordC, _ := h.mustCreate(base.sourceTable, base.tenant, base.admin, map[string]any{})["id"].(string)
	return h, filterFixture{
		linkFixture: base,
		recordA:     recordA, recordB: recordB, recordC: recordC,
		targetA: targetA, targetB: targetB,
	}
}

// queryIDs runs one filter query and returns the matched record ids.
func (h *harness) queryIDs(tableID, tenant, user string, filter map[string]any) []string {
	h.t.Helper()
	res := h.queryRecords(tableID, tenant, user, map[string]any{"filter": filter})
	if res.status != http.StatusOK {
		h.t.Fatalf("query: %d %s", res.status, res.raw)
	}
	ids := make([]string, 0, len(res.items()))
	for _, item := range res.items() {
		record, _ := item.(map[string]any)
		id, _ := record["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

func containsID(ids []string, want string) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

func TestLinkFiltersUseTheStoredID(t *testing.T) {
	h, f := newFilterFixture(t)

	eq := h.queryIDs(f.sourceTable, f.tenant, f.admin, map[string]any{
		"field": f.linkField, "op": "eq", "value": f.targetA,
	})
	if len(eq) != 1 || eq[0] != f.recordA {
		t.Fatalf("eq matched %v, want [%s]", eq, f.recordA)
	}

	// A comparison never matches a missing value, so neq keeps only the record
	// that references the other target.
	neq := h.queryIDs(f.sourceTable, f.tenant, f.admin, map[string]any{
		"field": f.linkField, "op": "neq", "value": f.targetA,
	})
	if len(neq) != 1 || neq[0] != f.recordB {
		t.Fatalf("neq matched %v, want [%s]", neq, f.recordB)
	}

	empty := h.queryIDs(f.sourceTable, f.tenant, f.admin, map[string]any{
		"field": f.linkField, "op": "is_empty",
	})
	if len(empty) != 1 || empty[0] != f.recordC {
		t.Fatalf("is_empty matched %v, want [%s]", empty, f.recordC)
	}

	notEmpty := h.queryIDs(f.sourceTable, f.tenant, f.admin, map[string]any{
		"field": f.linkField, "op": "is_not_empty",
	})
	if len(notEmpty) != 2 || !containsID(notEmpty, f.recordA) || !containsID(notEmpty, f.recordB) {
		t.Fatalf("is_not_empty matched %v", notEmpty)
	}

	// Clearing the cell makes it empty again and the id filter must not match.
	if res := h.patch("/v1/tables/"+f.sourceTable+"/records/"+f.recordA, map[string]any{
		"data": map[string]any{f.linkField: nil}, "version": 1,
	}, f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("clear link: %d %s", res.status, res.raw)
	}
	eq = h.queryIDs(f.sourceTable, f.tenant, f.admin, map[string]any{
		"field": f.linkField, "op": "eq", "value": f.targetA,
	})
	if len(eq) != 0 {
		t.Fatalf("a cleared link still matched: %v", eq)
	}
	if empty = h.queryIDs(f.sourceTable, f.tenant, f.admin, map[string]any{
		"field": f.linkField, "op": "is_empty",
	}); len(empty) != 2 {
		t.Fatalf("is_empty matched %v, want two records", empty)
	}
}

func TestLinkFilterRejectsUnsupportedOperators(t *testing.T) {
	h, f := newFilterFixture(t)
	res := h.queryRecords(f.sourceTable, f.tenant, f.admin, map[string]any{
		"filter": map[string]any{"field": f.linkField, "op": "contains", "value": "Acme"},
	})
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.operator_not_supported" {
		t.Fatalf("contains = %d %s, want 422 validation.operator_not_supported", res.status, res.raw)
	}
}

func TestLinkSortIsNotSupported(t *testing.T) {
	h, f := newFilterFixture(t)
	res := h.queryRecords(f.sourceTable, f.tenant, f.admin, map[string]any{
		"sort": []map[string]any{{"field": f.linkField, "direction": "asc"}},
	})
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("sort = %d %s, want 422", res.status, res.raw)
	}
	if code := res.code(); code != "validation.sort_not_supported" {
		t.Fatalf("code = %q: %s", code, res.raw)
	}
	if got, _ := res.details()["field"].(string); got != f.linkField {
		t.Fatalf("details.field = %q, want %q: %s", got, f.linkField, res.raw)
	}
}
