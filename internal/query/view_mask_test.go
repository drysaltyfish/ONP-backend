package query_test

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/query"
)

// TestPageMaskIsTheViewIntersection pins the seam ticket 09 uses: the view
// passes its visible field set as Mask and receives only the intersection with
// what the caller may read. A masked field is not reported as omitted by
// permission.
func TestPageMaskIsTheViewIntersection(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	visible := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "visible", Type: fieldtype.Text})
	hidden := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "hidden", Type: fieldtype.Text})
	record := h.mustCreate(f.table, f.tenant, f.owner, map[string]any{
		f.primary: "alpha", visible.ID: "shown", hidden.ID: "concealed",
	})
	_ = record

	page, err := h.query.Page(h.ctx(f.tenant, f.owner), f.table, query.Request{
		Limit: 10,
		Mask:  []string{f.primary, visible.ID},
	})
	if err != nil {
		t.Fatalf("masked page: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("rows = %d", len(page.Items))
	}
	got := page.Items[0]
	if _, present := got.Data[hidden.ID]; present {
		t.Fatalf("a field outside the view mask leaked: %v", got.Data)
	}
	if got.Data[visible.ID] != "shown" {
		t.Fatalf("visible field missing: %v", got.Data)
	}
	if len(got.FieldsOmitted) != 0 {
		t.Fatalf("a masked field is not omitted by permission: %v", got.FieldsOmitted)
	}

	// A mask naming a deleted or unknown field keeps nothing for it instead of
	// failing the read.
	other, err := h.query.Page(h.ctx(f.tenant, f.owner), f.table, query.Request{
		Limit: 10,
		Mask:  []string{f.primary, "01HX0000000000000000000099"},
	})
	if err != nil {
		t.Fatalf("unknown mask member: %v", err)
	}
	if len(other.Items) != 1 || len(other.Items[0].Data) != 1 {
		t.Fatalf("unknown mask member must be ignored: %v", other.Items[0].Data)
	}
}
