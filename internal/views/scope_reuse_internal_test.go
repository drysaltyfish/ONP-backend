package views

import (
	"context"
	"reflect"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
)

// countingReader is the record read pipeline of the scope-reuse case: it counts
// the two halves of a page read, so a view read that resolved the read context
// twice shows up as two preparations instead of one.
type countingReader struct {
	prepares    int
	pageReads   int
	prepared    records.ReadScope
	received    records.ReadScope
	preparedFor []string
	request     query.Request
}

func (r *countingReader) PrepareScope(_ context.Context, tableID string) (records.ReadScope, error) {
	r.prepares++
	r.preparedFor = append(r.preparedFor, tableID)
	return r.prepared, nil
}

func (r *countingReader) PageInScope(_ context.Context, scope records.ReadScope, req query.Request) (query.Page, error) {
	r.pageReads++
	r.received = scope
	r.request = req
	return query.Page{}, nil
}

func (r *countingReader) Aggregate(context.Context, string, query.AggregateRequest) (query.AggregateResult, error) {
	return query.AggregateResult{}, nil
}

// TestViewReadResolvesOneReadScope covers ticket 20c: one view read resolves the
// read context exactly once and reads the page inside that very scope.
//
// The view read used to pass the table id to the page entry, which resolved the
// policy, the field catalogue and the row predicate itself, so the read context
// of a request was parsed outside the view read's control and could not be
// counted. The counting reader is that observation point: prepares is the
// number of read contexts resolved for this request, pageReads proves the page
// read happened inside the prepared one, and RecordReader declares no table-id
// page entry at all, so a second resolution cannot compile here.
func TestViewReadResolvesOneReadScope(t *testing.T) {
	prepared := records.ReadScope{
		Table:  data.Table{ID: "tbl-1", TenantID: "tnt-1"},
		Fields: []data.Field{{ID: "fld-1", Name: "title"}},
	}
	reader := &countingReader{prepared: prepared}
	svc, err := New(Deps{Policy: &policy.Service{}, Records: reader, Registry: fieldtype.M1()})
	if err != nil {
		t.Fatalf("views.New: %v", err)
	}
	located := viewContext{
		view:  View{ID: "viw-1", TableID: "tbl-1", TenantID: "tnt-1", Type: TypeGrid, Visibility: VisibilityPublic},
		table: data.Table{ID: "tbl-1", TenantID: "tnt-1"},
	}
	if _, err := svc.readPage(context.Background(), located, pagination.Form{Limit: 20}); err != nil {
		t.Fatalf("readPage: %v", err)
	}
	if reader.prepares != 1 {
		t.Fatalf("the read resolved the read scope %d times, want exactly 1", reader.prepares)
	}
	if reader.pageReads != 1 {
		t.Fatalf("the read made %d page reads, want exactly 1", reader.pageReads)
	}
	if !reflect.DeepEqual(reader.preparedFor, []string{"tbl-1"}) {
		t.Fatalf("the read prepared the scope of %v, want the table of the view [tbl-1]", reader.preparedFor)
	}
	if !reflect.DeepEqual(reader.received, prepared) {
		t.Fatalf("the page read received scope %+v, want the prepared scope %+v", reader.received, prepared)
	}
	if reader.request.Limit != 20 {
		t.Fatalf("the page read received limit %d, want the form limit 20", reader.request.Limit)
	}
}
