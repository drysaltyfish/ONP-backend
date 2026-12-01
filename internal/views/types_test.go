package views_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// liftRateLimit raises the request rate of a tenant so a table-driven case can
// exercise several requests per view type without tripping the per-user bucket
// (default 20 requests/second). The rate limit itself is covered by its own
// ticket; here it would only make the case flaky.
func liftRateLimit(h *harness, tenantID string) {
	h.t.Helper()
	// A tenant override may only lower the global value: raise the platform
	// ceiling first, then write the override the fixture needs (ticket 16).
	platform := configsvc.Actor{UserID: testIDs.New(), Scopes: []string{"platform_admin"}}
	if _, err := h.Runtime.Config.SetGlobal(h.ctx(tenantID, platform.UserID), platform, []configsvc.Item{
		{Key: configsvc.KeyRateUser, Value: []byte("200")},
		{Key: configsvc.KeyRateTenant, Value: []byte("400")},
	}); err != nil {
		h.t.Fatalf("lift global rate limit: %v", err)
	}
	actor := configsvc.Actor{UserID: testIDs.New(), TenantID: tenantID, Scopes: []string{"tenant_admin"}}
	if _, err := h.Runtime.Config.SetTenantLimits(h.ctx(tenantID, actor.UserID), actor, tenantID,
		map[string]int{configsvc.KeyRateUser: 200, configsvc.KeyRateTenant: 400}); err != nil {
		h.t.Fatalf("lift rate limit: %v", err)
	}
}

// typeFields is the field set the view-type cases share: a single select to
// group by, a multi select and a number the group rule refuses, two dates for
// the calendar and gantt sections and a text column.
type typeFields struct {
	stage  string
	tags   string
	day    string
	due    string
	amount string
	note   string
}

func newTypeFields(h *harness, tenant, owner, tableID string) typeFields {
	h.t.Helper()
	return typeFields{
		stage: h.addField(tenant, owner, tableID, data.FieldInput{
			Name: "stage", Type: fieldtype.SingleSelect,
			Options: []fieldtype.Option{{ID: "opt-a", Name: "A"}, {ID: "opt-b", Name: "B"}},
		}).ID,
		tags: h.addField(tenant, owner, tableID, data.FieldInput{
			Name: "tags", Type: fieldtype.MultiSelect,
			Options: []fieldtype.Option{{ID: "tag-x", Name: "X"}},
		}).ID,
		day:    h.addField(tenant, owner, tableID, data.FieldInput{Name: "day", Type: fieldtype.Date}).ID,
		due:    h.addField(tenant, owner, tableID, data.FieldInput{Name: "due", Type: fieldtype.Date}).ID,
		amount: h.addField(tenant, owner, tableID, data.FieldInput{Name: "amount", Type: fieldtype.Number}).ID,
		note:   h.addField(tenant, owner, tableID, data.FieldInput{Name: "note", Type: fieldtype.Text}).ID,
	}
}

// diagnosticField returns the field member of the first diagnostic of a 422.
func diagnosticField(t *testing.T, res apiResponse) string {
	t.Helper()
	fields, _ := res.details()["fields"].([]any)
	if len(fields) == 0 {
		return ""
	}
	first, _ := fields[0].(map[string]any)
	field, _ := first["field"].(string)
	return field
}

// TestEveryViewTypeIsStoredReadAndCopied pins D2.1: the five product types are
// accepted, their type and configuration round-trip through the detail read and
// a duplicate keeps both, while a type outside the whitelist stays a 422.
func TestEveryViewTypeIsStoredReadAndCopied(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	f := newTypeFields(h, tenant, owner, tableID)

	cases := []struct {
		name     string
		viewType string
		config   map[string]any
		// check asserts one stored member of the configuration.
		check func(t *testing.T, config map[string]any)
	}{
		{
			name: "网格表", viewType: "grid",
			check: func(t *testing.T, config map[string]any) {
				if height, _ := config["row_height"].(string); height != "short" {
					t.Fatalf("grid row height = %v", config["row_height"])
				}
			},
		},
		{
			name: "看板", viewType: "kanban",
			config: map[string]any{"group": []any{f.stage}},
			check: func(t *testing.T, config map[string]any) {
				if got := stringsOf(config["group"]); !equalStrings(got, []string{f.stage}) {
					t.Fatalf("kanban group = %v, want [%s]", got, f.stage)
				}
			},
		},
		{
			name: "日历", viewType: "calendar",
			config: map[string]any{"date_field": f.day},
			check: func(t *testing.T, config map[string]any) {
				if config["date_field"] != f.day {
					t.Fatalf("calendar date_field = %v, want %s", config["date_field"], f.day)
				}
			},
		},
		{
			name: "甘特", viewType: "gantt",
			config: map[string]any{"start_field": f.day, "end_field": f.due},
			check: func(t *testing.T, config map[string]any) {
				if config["start_field"] != f.day || config["end_field"] != f.due {
					t.Fatalf("gantt span = %v..%v", config["start_field"], config["end_field"])
				}
			},
		},
		{
			name: "表单", viewType: "form",
			config: map[string]any{"form": map[string]any{"title": "报名", "fields": []any{f.note}}},
			check: func(t *testing.T, config map[string]any) {
				form, _ := config["form"].(map[string]any)
				if form["title"] != "报名" {
					t.Fatalf("form config = %v", config["form"])
				}
				if got := stringsOf(form["fields"]); !equalStrings(got, []string{f.note}) {
					t.Fatalf("form fields = %v", got)
				}
			},
		},
	}
	for _, c := range cases {
		body := map[string]any{"name": c.name, "type": c.viewType}
		if c.config != nil {
			body["config"] = c.config
		}
		created := h.createView(tableID, tenant, owner, body)
		if created.status != http.StatusCreated {
			t.Fatalf("%s create = %d %s", c.viewType, created.status, created.raw)
		}
		viewID := lastID(t, created)
		stored := h.getView(viewID, tenant, owner)
		if stored.status != http.StatusOK {
			t.Fatalf("%s get = %d %s", c.viewType, stored.status, stored.raw)
		}
		if stored.body["type"] != c.viewType {
			t.Fatalf("%s stored type = %v", c.viewType, stored.body["type"])
		}
		c.check(t, configOf(stored.body))
		// The read path serves every type through the same endpoint.
		if page := h.viewRecords(viewID, tenant, owner, ""); page.status != http.StatusOK {
			t.Fatalf("%s records = %d %s", c.viewType, page.status, page.raw)
		}
		copied := h.duplicateView(viewID, tenant, owner)
		if copied.status != http.StatusCreated {
			t.Fatalf("%s duplicate = %d %s", c.viewType, copied.status, copied.raw)
		}
		if copied.body["type"] != c.viewType {
			t.Fatalf("%s copy type = %v", c.viewType, copied.body["type"])
		}
		c.check(t, configOf(copied.body))
	}

	// A type outside the whitelist is still refused with the documented code.
	unknown := h.createView(tableID, tenant, owner, map[string]any{"name": "画册", "type": "gallery"})
	if unknown.status != http.StatusUnprocessableEntity || unknown.code() != "validation.view_type_unsupported" {
		t.Fatalf("gallery view = %d %s, want 422 validation.view_type_unsupported", unknown.status, unknown.code())
	}
	if missing := h.createView(tableID, tenant, owner, map[string]any{"name": "无类型"}); missing.status != http.StatusUnprocessableEntity {
		t.Fatalf("missing type = %d %s, want 422", missing.status, missing.raw)
	}
}

// TestViewTypeConfigValidationPointsAtTheSection pins D2.2: a configuration the
// type cannot use is a 422 validation.invalid whose diagnostic names the
// configuration section, so a client can repair the exact member.
func TestViewTypeConfigValidationPointsAtTheSection(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	f := newTypeFields(h, tenant, owner, tableID)

	cases := []struct {
		name     string
		viewType string
		config   map[string]any
		member   string
	}{
		{"kanban-missing-group", "kanban", nil, "config.group"},
		{"kanban-text-group", "kanban", map[string]any{"group": []any{f.note}}, "config.group"},
		{"kanban-two-groups", "kanban", map[string]any{"group": []any{f.stage, f.tags}}, "config.group"},
		{"calendar-missing-date", "calendar", nil, "config.date_field"},
		{"calendar-text-date", "calendar", map[string]any{"date_field": f.note}, "config.date_field"},
		{"gantt-missing-end", "gantt", map[string]any{"start_field": f.day}, "config.end_field"},
		{"gantt-text-start", "gantt", map[string]any{"start_field": f.note, "end_field": f.due}, "config.start_field"},
		{"gantt-same-field", "gantt", map[string]any{"start_field": f.day, "end_field": f.day}, "config.end_field"},
		{"form-missing-config", "form", nil, "config.form"},
		{"form-unknown-field", "form", map[string]any{"form": map[string]any{"fields": []any{testIDs.New()}}}, "config.form"},
		{"grid-too-many-groups", "grid", map[string]any{"group": []any{f.stage, f.tags, f.day}}, "config.group"},
		{"grid-unenumerable-group", "grid", map[string]any{"group": []any{f.amount}}, "config.group"},
		{"grid-duplicate-group", "grid", map[string]any{"group": []any{f.stage, f.stage}}, "config.group"},
		{"grid-unknown-group", "grid", map[string]any{"group": []any{testIDs.New()}}, "config.group"},
	}
	for _, c := range cases {
		body := map[string]any{"name": c.name, "type": c.viewType}
		if c.config != nil {
			body["config"] = c.config
		}
		res := h.createView(tableID, tenant, owner, body)
		if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
			t.Fatalf("%s = %d %s, want 422 validation.invalid", c.name, res.status, res.code())
		}
		if got := diagnosticField(t, res); got != c.member {
			t.Fatalf("%s diagnostic = %q, want %q (%s)", c.name, got, c.member, res.raw)
		}
	}

	// A saved configuration is validated the same way: PATCH of a kanban view
	// that drops the group field is refused at the same member.
	created := h.createView(tableID, tenant, owner, map[string]any{
		"name": "看板", "type": "kanban", "config": map[string]any{"group": []any{f.stage}},
	})
	if created.status != http.StatusCreated {
		t.Fatalf("create kanban: %d %s", created.status, created.raw)
	}
	patched := h.patchView(lastID(t, created), tenant, owner, map[string]any{
		"config": map[string]any{"group": []any{f.note}},
	})
	if patched.status != http.StatusUnprocessableEntity || diagnosticField(t, patched) != "config.group" {
		t.Fatalf("patch kanban group = %d %s", patched.status, patched.raw)
	}
}
