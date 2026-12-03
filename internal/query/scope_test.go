package query_test

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
)

// TestPageIsPreparedScopePlusPageInScope covers the split of the page entry
// (ticket 20c): Page stays the single call of a caller that reads one page, and
// it must answer exactly what PrepareScope and PageInScope answer when they are
// called one after the other. The view records read takes the second shape, so
// the two entries may not drift.
func TestPageIsPreparedScopePlusPageInScope(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 5)
	ctx := h.ctx(f.tenant, f.owner)
	req := query.Request{Limit: 3}

	composed, err := h.query.Page(ctx, f.table, req)
	if err != nil {
		t.Fatalf("Page: %v", err)
	}
	scope, err := h.query.PrepareScope(ctx, f.table)
	if err != nil {
		t.Fatalf("PrepareScope: %v", err)
	}
	split, err := h.query.PageInScope(ctx, scope, req)
	if err != nil {
		t.Fatalf("PageInScope: %v", err)
	}
	if !reflect.DeepEqual(composed.Items, split.Items) {
		t.Fatalf("Page and PrepareScope+PageInScope returned different items")
	}
	if (composed.Total == nil) != (split.Total == nil) {
		t.Fatalf("Page total %v, split total %v", composed.Total, split.Total)
	}
	if composed.Total != nil && *composed.Total != *split.Total {
		t.Fatalf("Page total %d, split total %d", *composed.Total, *split.Total)
	}
	if composed.NextCursor != split.NextCursor {
		t.Fatalf("Page next cursor %q, split next cursor %q", composed.NextCursor, split.NextCursor)
	}
}

// TestPageInScopeRefusesAnUnpreparedScope pins the other side of the contract:
// the page read never resolves a scope of its own, so a caller that forgot to
// prepare one gets a named internal error instead of a silently empty page.
func TestPageInScopeRefusesAnUnpreparedScope(t *testing.T) {
	h := newHarness(t)
	_, err := h.query.PageInScope(h.ctx("", ""), records.ReadScope{}, query.Request{Limit: 10})
	typed, ok := errs.As(err)
	if !ok || typed.Status != http.StatusInternalServerError {
		t.Fatalf("PageInScope without a prepared scope = %v, want a typed internal error", err)
	}
}
