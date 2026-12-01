package query

import (
	"strings"
	"testing"
)

// TestGroupOrderPrependsTheAggregateKeyOrder pins the shape of a grouped view
// read: the group dimensions come first, each orders by the whole stored JSON
// value (the expression the aggregate buckets are ordered by), and the view
// sort keys keep their own direction and order after them, with the record ID
// as the stable last tiebreak.
func TestGroupOrderPrependsTheAggregateKeyOrder(t *testing.T) {
	cat := testCatalog()
	spec, err := cat.compileSort([]SortKey{{Field: fid(1), Direction: "desc"}})
	if err != nil {
		t.Fatalf("compile sort: %v", err)
	}
	spec, err = cat.withGroupOrder([]string{fid(6), fid(7)}, spec)
	if err != nil {
		t.Fatalf("group order: %v", err)
	}
	prefix := "(data->'" + fid(6) + "') ASC NULLS LAST, (data->'" + fid(7) + "') ASC NULLS LAST"
	if !strings.HasPrefix(spec.order, prefix) {
		t.Fatalf("order = %s, want the group dimensions first", spec.order)
	}
	// The multi select and the checkbox are not sortable field types, which is
	// exactly why the group order has its own expression.
	if !strings.Contains(spec.order, "data->>'"+fid(1)+"' DESC NULLS LAST") {
		t.Fatalf("the view sort key lost its direction: %s", spec.order)
	}
	if !strings.HasSuffix(spec.order, "id ASC NULLS LAST") {
		t.Fatalf("the record id must stay the last term: %s", spec.order)
	}
	wantSignature := []string{fid(6) + ":asc", fid(7) + ":asc", fid(1) + ":desc", "id:asc"}
	if !sameStrings(spec.signature, wantSignature) {
		t.Fatalf("signature = %v, want %v", spec.signature, wantSignature)
	}
	// Without group dimensions the compiled sort is returned unchanged.
	plain, err := cat.withGroupOrder(nil, spec)
	if err != nil || plain.order != spec.order {
		t.Fatalf("an ungrouped read must not change its order: %s %v", plain.order, err)
	}
}

// TestGroupOrderRefusesUnusableDimensions pins the error contract of the group
// dimensions: an unknown field is a 422, a field the caller may not read is the
// same 403 as a sort key, a type without a groupable value is a 422 and the
// dimension list is capped like the aggregate.
func TestGroupOrderRefusesUnusableDimensions(t *testing.T) {
	cat := testCatalog()
	_, err := cat.withGroupOrder([]string{fid(99)}, sortSpec{})
	assertAPIError(t, err, 422, "validation.invalid")
	_, err = cat.withGroupOrder([]string{"not-a-field"}, sortSpec{})
	assertAPIError(t, err, 422, "validation.invalid")
	_, err = cat.withGroupOrder([]string{fid(2)}, sortSpec{})
	assertAPIError(t, err, 422, "validation.invalid")
	_, err = cat.withGroupOrder([]string{fid(5), fid(6), fid(7)}, sortSpec{})
	assertAPIError(t, err, 422, "validation.invalid")
	_, err = cat.withGroupOrder([]string{fid(5), fid(5)}, sortSpec{})
	assertAPIError(t, err, 422, "validation.invalid")

	restricted := testCatalog()
	restricted.restrict([]string{fid(1)})
	_, err = restricted.withGroupOrder([]string{fid(5)}, sortSpec{})
	assertAPIError(t, err, 403, "field.forbidden")
}

// TestGroupedReadRefusesACursor pins the pagination rule: a grouped read is
// offset-only, so a cursor is the documented 422 instead of a keyset walk whose
// tuple does not carry the group dimensions.
func TestGroupedReadRefusesACursor(t *testing.T) {
	cat := testCatalog()
	_, err := cat.build([]byte("0123456789abcdef0123456789abcdef"), "table", "tenant",
		Request{Cursor: "v1.e30.e30", GroupOrder: []string{fid(5)}}, nil, 10, nil)
	assertAPIError(t, err, 422, "pagination.cursor_unsupported")
}
