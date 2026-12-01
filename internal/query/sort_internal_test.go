package query

import (
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// TestSortDefaultsToCreationTimeAndID pins the default order: creation time
// ascending with the record ID as the stable tiebreak.
func TestSortDefaultsToCreationTimeAndID(t *testing.T) {
	spec, err := testCatalog().compileSort(nil)
	if err != nil {
		t.Fatalf("default sort: %v", err)
	}
	if !strings.Contains(spec.order, "created_at ASC NULLS LAST") || !strings.Contains(spec.order, "id ASC") {
		t.Fatalf("order = %s", spec.order)
	}
	if len(spec.signature) != 2 || spec.signature[0] != "created_at:asc" || spec.signature[1] != "id:asc" {
		t.Fatalf("signature = %v", spec.signature)
	}
}

// TestSortAppendsTheIDTiebreakAlways checks every key list ends with the record
// ID in ascending order, even for descending primary keys.
func TestSortAppendsTheIDTiebreakAlways(t *testing.T) {
	spec, err := testCatalog().compileSort([]SortKey{{Field: fid(1), Direction: "desc"}})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !strings.Contains(spec.order, "DESC NULLS LAST") {
		t.Fatalf("nulls must sort last for a descending key: %s", spec.order)
	}
	if !strings.HasSuffix(strings.TrimSpace(spec.order), "id ASC NULLS LAST") {
		t.Fatalf("the id tiebreak must stay ascending: %s", spec.order)
	}
	if len(spec.signature) != 2 || spec.signature[1] != "id:asc" {
		t.Fatalf("signature = %v", spec.signature)
	}
}

// TestSortUsesTheTypeCast pins the expression of each family: numbers compare
// numerically, a person field sorts by its first id and text by collation.
func TestSortUsesTheTypeCast(t *testing.T) {
	cat := testCatalog()
	spec, err := cat.compileSort([]SortKey{{Field: fid(2), Direction: "asc"}})
	if err != nil || !strings.Contains(spec.order, "::numeric") {
		t.Fatalf("number sort = %s %v", spec.order, err)
	}
	spec, err = cat.compileSort([]SortKey{{Field: fid(9), Direction: "asc"}})
	if err != nil || !strings.Contains(spec.order, "data->'"+fid(9)+"'->>0") {
		t.Fatalf("multi person sort = %s %v", spec.order, err)
	}
	spec, err = cat.compileSort([]SortKey{{Field: fid(3), Direction: "asc"}})
	if err != nil || !strings.Contains(spec.order, "data->>'"+fid(3)+"'") {
		t.Fatalf("date sort = %s %v", spec.order, err)
	}
}

// TestSortRejectsUnsupportedTypesAndBadShapes pins the error codes of the sort
// contract.
func TestSortRejectsUnsupportedTypesAndBadShapes(t *testing.T) {
	cat := testCatalog()
	for _, fieldID := range []string{fid(6), fid(7)} {
		_, err := cat.compileSort([]SortKey{{Field: fieldID, Direction: "asc"}})
		assertAPIError(t, err, 422, "validation.sort_not_supported")
	}
	_, err := cat.compileSort([]SortKey{{Field: fid(1), Direction: "up"}})
	assertAPIError(t, err, 422, "validation.invalid")
	_, err = cat.compileSort([]SortKey{{Field: "not-a-field", Direction: "asc"}})
	assertAPIError(t, err, 422, "validation.invalid")
	_, err = cat.compileSort([]SortKey{{Field: fid(99), Direction: "asc"}})
	assertAPIError(t, err, 403, "field.forbidden")
	_, err = cat.compileSort([]SortKey{
		{Field: fid(1), Direction: "asc"},
		{Field: fid(2), Direction: "asc"},
		{Field: fid(3), Direction: "asc"},
		{Field: fid(4), Direction: "asc"},
	})
	assertAPIError(t, err, 422, "validation.invalid")
	if _, err := cat.compileSort([]SortKey{
		{Field: fid(1), Direction: "asc"},
		{Field: fid(2), Direction: "desc"},
		{Field: fid(3), Direction: "asc"},
	}); err != nil {
		t.Fatalf("three keys must be accepted: %v", err)
	}
}

// TestSortRejectsUnreadableField keeps a sort reference to a field the caller
// cannot read at 403, exactly like a filter reference.
func TestSortRejectsUnreadableField(t *testing.T) {
	cat := newTestCatalog(testFields())
	cat.restrict([]string{fid(2)})
	_, err := cat.compileSort([]SortKey{{Field: fid(1), Direction: "asc"}})
	assertAPIError(t, err, 403, "field.forbidden")
}

var _ = fieldtype.Text
