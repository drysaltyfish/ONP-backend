package views_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// textType is the conversion target of the retyped calendar dimension.
var textType = fieldtype.Text

// TestDeletedGroupFieldDegradesAndIsRepairable pins the degradation rule of
// F-VEW-003/D2.9: a view whose group dimension was deleted keeps serving its
// rows without a grouping and says so in warnings, and a PATCH repairs it.
func TestDeletedGroupFieldDegradesAndIsRepairable(t *testing.T) {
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
	if err := h.Runtime.Data.DeleteField(h.ctx(tenant, owner), tableID, f.stage); err != nil {
		t.Fatalf("delete group field: %v", err)
	}

	degraded := h.viewRecords(viewID, tenant, owner, "")
	if degraded.status != http.StatusOK {
		t.Fatalf("a deleted group field must not break the read: %d %s", degraded.status, degraded.raw)
	}
	if len(degraded.items()) != 3 {
		t.Fatalf("rows = %d, want the three surviving rows", len(degraded.items()))
	}
	if groups := degraded.groups(); len(groups) != 0 {
		t.Fatalf("a degraded view must not report groups: %v", groups)
	}
	warnings := degraded.warnings()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one for the deleted group field", warnings)
	}
	warning, _ := warnings[0].(map[string]any)
	if warning["field"] != f.stage || warning["code"] != "view.field_deleted" {
		t.Fatalf("warning = %v", warning)
	}
	if message, _ := warning["message"].(string); message == "" {
		t.Fatalf("the warning must explain the degradation")
	}

	// Repairing the configuration through PATCH restores the grouping.
	repaired := h.patchView(viewID, tenant, owner, map[string]any{
		"config": map[string]any{"group": []any{f.tags}},
	})
	if repaired.status != http.StatusOK {
		t.Fatalf("repair grouped view: %d %s", repaired.status, repaired.raw)
	}
	restored := h.viewRecords(viewID, tenant, owner, "")
	if restored.status != http.StatusOK {
		t.Fatalf("repaired read: %d %s", restored.status, restored.raw)
	}
	if len(restored.warnings()) != 0 {
		t.Fatalf("a repaired view must not warn: %v", restored.warnings())
	}
	if len(restored.groups()) == 0 {
		t.Fatalf("the repaired view carries no group summary: %s", restored.raw)
	}
}

// TestTypeSpecificFieldDegradesTheRead pins the same rule for the calendar and
// gantt sections: a deleted or retyped dimension degrades the read with a
// warning instead of failing it.
func TestTypeSpecificFieldDegradesTheRead(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	f := newGroupFixture(h, tenant, owner, tableID)
	f.seed(h, tenant, owner, tableID, primary.ID)

	calendarDay := h.addField(tenant, owner, tableID, data.FieldInput{Name: "calendar_day", Type: fieldtype.Date})
	calendar := h.createView(tableID, tenant, owner, map[string]any{
		"name": "日历", "type": "calendar",
		"config": map[string]any{"date_field": calendarDay.ID},
	})
	if calendar.status != http.StatusCreated {
		t.Fatalf("create calendar view: %d %s", calendar.status, calendar.raw)
	}
	calendarID := lastID(t, calendar)

	// Converting the date dimension to text keeps the field but makes the
	// section unusable: the read degrades with the configuration warning.
	if _, err := h.Runtime.Data.UpdateField(h.ctx(tenant, owner), tableID, calendarDay.ID,
		data.FieldPatch{Type: &textType}); err != nil {
		t.Fatalf("convert date field to text: %v", err)
	}
	degraded := h.viewRecords(calendarID, tenant, owner, "")
	if degraded.status != http.StatusOK {
		t.Fatalf("a retyped date field must not break the read: %d %s", degraded.status, degraded.raw)
	}
	warnings := degraded.warnings()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one for the retyped date field", warnings)
	}
	warning, _ := warnings[0].(map[string]any)
	if warning["field"] != calendarDay.ID || warning["code"] != "view.config_degraded" {
		t.Fatalf("warning = %v", warning)
	}

	// Deleting the dimension is the same degradation under the deleted code.
	start := h.addField(tenant, owner, tableID, data.FieldInput{Name: "start", Type: fieldtype.Date})
	end := h.addField(tenant, owner, tableID, data.FieldInput{Name: "end", Type: fieldtype.Date})
	gantt := h.createView(tableID, tenant, owner, map[string]any{
		"name": "甘特", "type": "gantt",
		"config": map[string]any{"start_field": start.ID, "end_field": end.ID},
	})
	if gantt.status != http.StatusCreated {
		t.Fatalf("create gantt view: %d %s", gantt.status, gantt.raw)
	}
	ganttID := lastID(t, gantt)
	if err := h.Runtime.Data.DeleteField(h.ctx(tenant, owner), tableID, end.ID); err != nil {
		t.Fatalf("delete gantt end field: %v", err)
	}
	degraded = h.viewRecords(ganttID, tenant, owner, "")
	if degraded.status != http.StatusOK {
		t.Fatalf("a deleted gantt field must not break the read: %d %s", degraded.status, degraded.raw)
	}
	warnings = degraded.warnings()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one for the deleted gantt field", warnings)
	}
	warning, _ = warnings[0].(map[string]any)
	if warning["field"] != end.ID || warning["code"] != "view.field_deleted" {
		t.Fatalf("warning = %v", warning)
	}
}
