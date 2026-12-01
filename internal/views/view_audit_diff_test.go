package views_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// viewUpdateAudit loads the newest view.update audit row of one view as the
// two decoded summaries. A missing side stays nil, which is exactly what the
// pre-fix rows look like.
func (h *harness) viewUpdateAudit(t *testing.T, viewID string) (map[string]any, map[string]any) {
	t.Helper()
	var beforeRaw, afterRaw []byte
	if err := h.Pool.QueryRow(context.Background(),
		`SELECT before_summary, after_summary FROM audit_logs
		 WHERE action=$1 AND resource_type=$2 AND resource_id=$3
		 ORDER BY created_at DESC, id DESC LIMIT 1`,
		"view.update", "view", viewID).Scan(&beforeRaw, &afterRaw); err != nil {
		t.Fatalf("load view.update audit row: %v", err)
	}
	var before, after map[string]any
	if len(beforeRaw) > 0 {
		if err := json.Unmarshal(beforeRaw, &before); err != nil {
			t.Fatalf("decode before_summary %s: %v", beforeRaw, err)
		}
	}
	if len(afterRaw) > 0 {
		if err := json.Unmarshal(afterRaw, &after); err != nil {
			t.Fatalf("decode after_summary %s: %v", afterRaw, err)
		}
	}
	return before, after
}

// TestViewUpdateAuditRecordsTheConfigurationDiff pins F-VEW-007: "Given 成功
// 更新视图配置，Then 审计 view.update 记录前后配置差异". Both sides of the change
// must be readable: the name and version before and after, and every
// configuration section the write changed with its old and its new value. A
// section the write did not touch stays out, so the row answers what changed
// instead of repeating the whole stored configuration.
func TestViewUpdateAuditRecordsTheConfigurationDiff(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	viewID := h.listViews(tableID, tenant, owner).item(0)["id"].(string)

	patched := h.patchView(viewID, tenant, owner, map[string]any{
		"name": "改名",
		"config": map[string]any{
			"filter": map[string]any{"field": primary.ID, "op": "is_empty"},
			"sort":   []any{map[string]any{"field": primary.ID, "direction": "desc"}},
		},
	})
	if patched.status != http.StatusOK {
		t.Fatalf("patch view = %d %s, want 200", patched.status, patched.raw)
	}

	before, after := h.viewUpdateAudit(t, viewID)
	if before == nil || after == nil {
		t.Fatalf("view.update audit before=%v after=%v, want both sides of the change", before, after)
	}
	if before["name"] != "表格" || after["name"] != "改名" {
		t.Fatalf("audit name before=%v after=%v, want 表格 -> 改名", before["name"], after["name"])
	}
	if version, _ := before["version"].(float64); version != 1 {
		t.Fatalf("audit before version = %v, want 1", before["version"])
	}
	if version, _ := after["version"].(float64); version != 2 {
		t.Fatalf("audit after version = %v, want 2", after["version"])
	}

	// The filter did not exist before the write; the new value is recorded.
	if _, present := before["filter"]; present {
		t.Fatalf("before carries a filter the view never had: %v", before["filter"])
	}
	afterFilter, _ := after["filter"].(map[string]any)
	if afterFilter["op"] != "is_empty" {
		t.Fatalf("after filter = %v, want op is_empty", after["filter"])
	}

	// A section created by the write appears as a new after value.
	if _, present := before["sort"]; present {
		t.Fatalf("before carries a sort the view never had: %v", before["sort"])
	}
	sortEntries, _ := after["sort"].([]any)
	if len(sortEntries) != 1 {
		t.Fatalf("after sort = %v, want one sort key", after["sort"])
	}

	// Untouched sections stay out of the audit: it records the diff, not a dump.
	for _, section := range []string{"row_height", "group", "form", "date_field"} {
		if _, present := before[section]; present {
			t.Fatalf("before repeats the unchanged %q section: %v", section, before[section])
		}
		if _, present := after[section]; present {
			t.Fatalf("after repeats the unchanged %q section: %v", section, after[section])
		}
	}
}

// TestFormConfigAuditRecordsTheFormDiff is the form half of F-VEW-007: the
// form endpoint writes the same view.update action, so its audit row also
// carries the form section before and after the write.
func TestFormConfigAuditRecordsTheFormDiff(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	f := newFormFixture(t, h, tenant, owner, tableID)
	created := h.createFormView(tableID, tenant, owner, map[string]any{
		"title": "报名",
		"fields": []any{
			map[string]any{"field_id": f.note, "required": true},
		},
	})
	if created.status != http.StatusCreated {
		t.Fatalf("create form view = %d %s, want 201", created.status, created.raw)
	}
	viewID, _ := created.body["id"].(string)

	patched := h.patchForm(viewID, tenant, owner, map[string]any{
		"title": "报名表",
		"fields": []any{
			map[string]any{"field_id": f.note, "required": true},
			map[string]any{"field_id": f.amount, "hidden": true, "position": 1},
		},
	})
	if patched.status != http.StatusOK {
		t.Fatalf("patch form = %d %s, want 200", patched.status, patched.raw)
	}

	before, after := h.viewUpdateAudit(t, viewID)
	if before == nil || after == nil {
		t.Fatalf("form write audit before=%v after=%v, want both sides", before, after)
	}
	beforeForm, _ := before["form"].(map[string]any)
	afterForm, _ := after["form"].(map[string]any)
	if beforeForm["title"] != "报名" {
		t.Fatalf("before form = %v, want the stored title 报名", before["form"])
	}
	if afterForm["title"] != "报名表" {
		t.Fatalf("after form = %v, want the written title 报名表", after["form"])
	}
}
