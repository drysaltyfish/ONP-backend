package views

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/query"
)

// TestGroupWhitelistHasOneSource pins F-VEW-003: the group dimensions a view
// may store are the same set the aggregate groups by, and the set lives in one
// place.
//
// The expectation below comes from docs/views.md (D2.3), not from the code: the
// save path and the read path may each decide how to report a refused member,
// but the membership question has exactly one answer.
func TestGroupWhitelistHasOneSource(t *testing.T) {
	documented := map[fieldtype.Type]bool{
		fieldtype.Text:         true,
		fieldtype.SingleSelect: true,
		fieldtype.MultiSelect:  true,
		fieldtype.Date:         true,
		fieldtype.Checkbox:     true,
		fieldtype.User:         true,
		fieldtype.Link:         true,
		fieldtype.DuplexLink:   true,
	}
	types := append(fieldtype.M1Types(), fieldtype.Link, fieldtype.DuplexLink, fieldtype.Lookup)
	for _, fieldType := range types {
		byID := map[string]data.Field{"f": {ID: "f", Type: fieldType}}
		accepted := validateGroup(byID, []string{"f"}) == nil
		if accepted != documented[fieldType] {
			t.Fatalf("validateGroup(%s) accepted=%v, docs/views.md says %v", fieldType, accepted, documented[fieldType])
		}
		if got := query.GroupableType(fieldType); got != documented[fieldType] {
			t.Fatalf("query.GroupableType(%s) = %v, docs/views.md says %v", fieldType, got, documented[fieldType])
		}
		if accepted != query.GroupableType(fieldType) {
			t.Fatalf("the save path and the aggregate disagree about %s: validateGroup accepted=%v, query.GroupableType=%v",
				fieldType, accepted, query.GroupableType(fieldType))
		}
	}
}
