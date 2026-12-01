package records

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// TestRowPredicateZeroValueIsAnAbsentBoundary pins the zero-value semantics of
// a row predicate (core-identity P2): the empty predicate means "no boundary",
// never "deny all".
//
// The distinction matters because the authorization layer hands the read and
// write paths the same value for "this role is unrestricted" and for "this role
// has no reader" (an empty merged predicate). Restricts is the one place that
// decision is made, so a consumer asks the type instead of re-deriving the
// meaning from len(map).
func TestRowPredicateZeroValueIsAnAbsentBoundary(t *testing.T) {
	var unset RowPredicate
	if unset.Restricts() {
		t.Fatal("the zero RowPredicate must not restrict")
	}
	if (RowPredicate{}).Restricts() {
		t.Fatal("an empty RowPredicate must not restrict")
	}
	fields := predicateFields()
	cellData := predicateData()
	if !MatchesPredicate(fieldtype.M1(), nil, cellData, unset) {
		t.Fatal("an absent boundary must not deny a row; a deny-all must be expressed elsewhere")
	}

	// Any parsed boundary restricts, even when the predicate happens to match
	// every row: Restricts reports the presence of a boundary, not its effect.
	boundary := RowPredicate(map[string]any{"field": "title", "op": fieldtype.OpIsNotEmpty})
	if !boundary.Restricts() {
		t.Fatal("a parsed predicate must report that it restricts")
	}
	// A predicate the interpreter cannot evaluate is still a boundary: the
	// write path denies, it never widens.
	broken := RowPredicate(map[string]any{"field": "no-such-field", "op": fieldtype.OpEq, "value": "x"})
	if !broken.Restricts() {
		t.Fatal("an unevaluable predicate still restricts the row set")
	}
	if matchesPredicate(fieldtype.M1(), fields, cellData, broken) {
		t.Fatal("an unevaluable predicate must not match a row")
	}
}
