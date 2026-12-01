package views_test

import (
	"net/http"
	"testing"
)

// TestViewDetailReportsConfigurationWarnings pins the M2-19 contract fix: the
// view detail and the view update answer with the same configuration
// degradations the view read reports (spec D2.9/D8.1). A client that fetches the
// view to repair it must see which stored members are broken instead of guessing
// from the degraded record read.
func TestViewDetailReportsConfigurationWarnings(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	f := newGroupFixture(h, tenant, owner, tableID)
	f.seed(h, tenant, owner, tableID, primary.ID)

	view := h.createView(tableID, tenant, owner, map[string]any{
		"name": "按阶段", "type": "grid",
		"config": map[string]any{"group": []any{f.stage}},
	})
	if view.status != http.StatusCreated {
		t.Fatalf("create grouped view: %d %s", view.status, view.raw)
	}
	viewID := lastID(t, view)

	// A healthy configuration has nothing to report, and the member is omitted
	// rather than sent as an empty list.
	healthy := h.getView(viewID, tenant, owner)
	if healthy.status != http.StatusOK {
		t.Fatalf("view detail: %d %s", healthy.status, healthy.raw)
	}
	if warnings := healthy.warnings(); len(warnings) != 0 {
		t.Fatalf("a healthy view must not report warnings: %v", warnings)
	}

	if err := h.Runtime.Data.DeleteField(h.ctx(tenant, owner), tableID, f.stage); err != nil {
		t.Fatalf("delete group field: %v", err)
	}

	detail := h.getView(viewID, tenant, owner)
	if detail.status != http.StatusOK {
		t.Fatalf("degraded view detail: %d %s", detail.status, detail.raw)
	}
	warnings := detail.warnings()
	if len(warnings) != 1 {
		t.Fatalf("detail warnings = %v, want one for the deleted group field", warnings)
	}
	warning, _ := warnings[0].(map[string]any)
	if warning["field"] != f.stage || warning["code"] != "view.field_deleted" {
		t.Fatalf("detail warning = %v", warning)
	}

	// The update response carries the same warnings: a repair that does not
	// touch the broken member still reports it.
	renamed := h.patchView(viewID, tenant, owner, map[string]any{"name": "按阶段 2"})
	if renamed.status != http.StatusOK {
		t.Fatalf("rename view: %d %s", renamed.status, renamed.raw)
	}
	if got := renamed.warnings(); len(got) != 1 {
		t.Fatalf("update warnings = %v, want one for the deleted group field", got)
	}

	repaired := h.patchView(viewID, tenant, owner, map[string]any{
		"config": map[string]any{"group": []any{f.tags}},
	})
	if repaired.status != http.StatusOK {
		t.Fatalf("repair view: %d %s", repaired.status, repaired.raw)
	}
	if got := repaired.warnings(); len(got) != 0 {
		t.Fatalf("a repaired view must not warn: %v", got)
	}
	if repaired.body["name"] != "按阶段 2" {
		t.Fatalf("repair must keep the renamed view: %s", repaired.raw)
	}
}
