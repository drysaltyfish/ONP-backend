package views_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// The form surface of ticket 11: the configuration of a form view (field
// order, required, hint, hidden, submission limits) is read and written
// through its own endpoint, while the public submission endpoint stays M3.
// The fixture and the assertions of this file are the acceptance cases of
// .scratch/m2-presentation/issues/11-form-view.md.

// formFixture is the field set the form cases share: the two client-writable
// columns a form asks for and the server-maintained creation time the required
// rule refuses.
type formFixture struct {
	note    string
	amount  string
	created string
}

func newFormFixture(t *testing.T, h *harness, tenant, owner, tableID string) formFixture {
	t.Helper()
	f := formFixture{
		note:   h.addField(tenant, owner, tableID, data.FieldInput{Name: "note", Type: fieldtype.Text}).ID,
		amount: h.addField(tenant, owner, tableID, data.FieldInput{Name: "amount", Type: fieldtype.Number}).ID,
	}
	for _, field := range h.fields(tenant, owner, tableID) {
		if field.Type == fieldtype.CreatedTime {
			f.created = field.ID
		}
	}
	if f.created == "" {
		t.Fatalf("the table has no created_time field")
	}
	return f
}

// createFormView creates one form view with the given form section.
func (h *harness) createFormView(tableID, tenant, user string, form map[string]any) apiResponse {
	return h.createView(tableID, tenant, user, map[string]any{
		"name": "报名表-" + testIDs.New()[17:], "type": "form",
		"config": map[string]any{"form": form},
	})
}

func (h *harness) getForm(viewID, tenant, user string) apiResponse {
	return h.get("/v1/views/"+viewID+"/form", tenant, user)
}

func (h *harness) patchForm(viewID, tenant, user string, body any) apiResponse {
	return h.do(request{method: http.MethodPatch, path: "/v1/views/" + viewID + "/form",
		body: body, tenant: tenant, user: user})
}

// formFieldsOf returns the form field entries of a form configuration body.
func formFieldsOf(res apiResponse) []map[string]any {
	entries, _ := res.body["fields"].([]any)
	out := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		item, _ := entry.(map[string]any)
		out = append(out, item)
	}
	return out
}

// formFieldIDs returns the field ids of a form configuration in order.
func formFieldIDs(res apiResponse) []string {
	out := make([]string, 0)
	for _, entry := range formFieldsOf(res) {
		id, _ := entry["field_id"].(string)
		out = append(out, id)
	}
	return out
}

// submitLimitOf returns the submission limits of a form configuration body.
func submitLimitOf(res apiResponse) map[string]any {
	limit, _ := res.body["submit_limit"].(map[string]any)
	return limit
}

// formDiagnostics returns the diagnostic members of a 422 in order.
func formDiagnostics(res apiResponse) []string {
	fields, _ := res.details()["fields"].([]any)
	out := make([]string, 0, len(fields))
	for _, entry := range fields {
		item, _ := entry.(map[string]any)
		member, _ := item["field"].(string)
		out = append(out, member)
	}
	return out
}

// containsString reports whether the list carries the value.
func containsString(list []string, want string) bool {
	for _, value := range list {
		if value == want {
			return true
		}
	}
	return false
}

// TestFormConfigIsReadAndWritten pins F-VEW-008/D2.8: a form view carries the
// field order, required flags and hints of its form, the submission limits are
// stored as one object, the write bumps the view version and leaves the
// view.update audit row, and a non-form view refuses a form configuration
// while still answering the read with an empty one.
func TestFormConfigIsReadAndWritten(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	f := newFormFixture(t, h, tenant, owner, tableID)

	created := h.createFormView(tableID, tenant, owner, map[string]any{
		"title":  "报名",
		"fields": []any{map[string]any{"field_id": f.note, "required": true, "hint": "你的名字"}},
	})
	if created.status != http.StatusCreated {
		t.Fatalf("create form view: %d %s", created.status, created.raw)
	}
	viewID := lastID(t, created)

	read := h.getForm(viewID, tenant, owner)
	if read.status != http.StatusOK {
		t.Fatalf("GET form = %d %s, want 200", read.status, read.raw)
	}
	if read.body["title"] != "报名" {
		t.Fatalf("form title = %v", read.body["title"])
	}
	if got := formFieldIDs(read); !equalStrings(got, []string{f.note}) {
		t.Fatalf("form fields = %v, want [%s]", got, f.note)
	}
	entry := formFieldsOf(read)[0]
	if required, _ := entry["required"].(bool); !required {
		t.Fatalf("required = %v, want true", entry["required"])
	}
	if entry["hint"] != "你的名字" {
		t.Fatalf("hint = %v", entry["hint"])
	}
	if position, _ := entry["position"].(float64); position != 0 {
		t.Fatalf("position = %v, want 0", entry["position"])
	}
	limit := submitLimitOf(read)
	if limit == nil {
		t.Fatalf("a form read always reports the submission limits: %s", read.raw)
	}
	if once, _ := limit["once_per_identity"].(bool); once {
		t.Fatalf("a fresh form must not limit the identity: %v", limit)
	}
	if limit["total"] != nil || limit["opens_at"] != nil || limit["closes_at"] != nil {
		t.Fatalf("a fresh form must not limit submissions: %v", limit)
	}

	audited := h.auditCount(tenant, "view.update")
	patched := h.patchForm(viewID, tenant, owner, map[string]any{
		"title": "报名表",
		"fields": []any{
			map[string]any{"field_id": f.note, "required": true, "hint": "你的名字", "position": 1},
			map[string]any{"field_id": f.amount, "hidden": true, "position": 0},
		},
		"submit_limit": map[string]any{
			"once_per_identity": true, "total": 10,
			"opens_at": "2030-01-01T00:00:00Z", "closes_at": "2030-02-01T00:00:00Z",
		},
	})
	if patched.status != http.StatusOK {
		t.Fatalf("PATCH form = %d %s, want 200", patched.status, patched.raw)
	}
	if got := formFieldIDs(patched); !equalStrings(got, []string{f.amount, f.note}) {
		t.Fatalf("patched form order = %v, want [%s %s]", got, f.amount, f.note)
	}
	storedLimit := submitLimitOf(patched)
	if once, _ := storedLimit["once_per_identity"].(bool); !once {
		t.Fatalf("once_per_identity = %v, want true", storedLimit["once_per_identity"])
	}
	if total, _ := storedLimit["total"].(float64); total != 10 {
		t.Fatalf("total = %v, want 10", storedLimit["total"])
	}
	if storedLimit["opens_at"] != "2030-01-01T00:00:00Z" || storedLimit["closes_at"] != "2030-02-01T00:00:00Z" {
		t.Fatalf("window = %v", storedLimit)
	}

	// The write is a view edit: the version moves and the audit row is the
	// generic view.update one, so the configuration collaboration channel of
	// ticket 12 sees the same event as any other configuration change.
	stored := h.getView(viewID, tenant, owner)
	if version, _ := stored.body["version"].(float64); version != 2 {
		t.Fatalf("view version = %v, want 2", stored.body["version"])
	}
	if got := h.auditCount(tenant, "view.update"); got != audited+1 {
		t.Fatalf("view.update audit rows = %d, want %d", got, audited+1)
	}
	form, _ := configOf(stored.body)["form"].(map[string]any)
	if form["title"] != "报名表" {
		t.Fatalf("stored form = %v", form)
	}

	// A grid view has no form configuration. The read answers with the empty
	// shape (not a 404) and the write is refused as a configuration mistake.
	gridID := h.listViews(tableID, tenant, owner).item(0)["id"].(string)
	empty := h.getForm(gridID, tenant, owner)
	if empty.status != http.StatusOK {
		t.Fatalf("GET form of a grid view = %d %s, want 200", empty.status, empty.raw)
	}
	if got := formFieldIDs(empty); len(got) != 0 {
		t.Fatalf("a grid view must not carry form fields: %v", got)
	}
	refused := h.patchForm(gridID, tenant, owner, map[string]any{"fields": []any{}})
	if refused.status != http.StatusUnprocessableEntity || refused.code() != "validation.invalid" {
		t.Fatalf("PATCH form of a grid view = %d %s, want 422 validation.invalid", refused.status, refused.code())
	}
	if got := formDiagnostics(refused); !containsString(got, "config.form") {
		t.Fatalf("diagnostics = %v, want config.form", got)
	}

	// The public submission endpoint stays M3: M2 answers 404 and the
	// specification keeps its x-reason.
	public := h.do(request{method: http.MethodPost,
		path: "/v1/public/forms/" + viewID + "/submissions",
		body: map[string]any{"data": map[string]any{}}, tenant: tenant, user: owner})
	if public.status != http.StatusNotFound {
		t.Fatalf("public submission = %d %s, want 404 in M2", public.status, public.raw)
	}
}

// TestFormConfigValidation pins the save-time rules of D2.8: every field entry
// must name an active field of the table exactly once, a required flag needs a
// field type that can be required, and the submission limits are a positive
// total plus an ordered time window. The diagnostics name the member and the
// list index so a client can repair the exact entry.
func TestFormConfigValidation(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	f := newFormFixture(t, h, tenant, owner, tableID)

	cases := []struct {
		name   string
		form   map[string]any
		member string
		field  string
	}{
		{
			name:   "unknown-field",
			form:   map[string]any{"fields": []any{map[string]any{"field_id": testIDs.New()}}},
			member: "config.form.fields[0]",
		},
		{
			name: "duplicate-field",
			form: map[string]any{"fields": []any{
				map[string]any{"field_id": f.note}, map[string]any{"field_id": f.note},
			}},
			member: "config.form.fields[1]",
		},
		{
			name:   "required-on-a-server-field",
			form:   map[string]any{"fields": []any{map[string]any{"field_id": f.created, "required": true}}},
			member: "config.form.fields[0]", field: f.created,
		},
		{
			name:   "entry-without-field",
			form:   map[string]any{"fields": []any{map[string]any{"required": true}}},
			member: "config.form.fields[0]",
		},
		{
			name:   "total-zero",
			form:   map[string]any{"submit_limit": map[string]any{"total": 0}},
			member: "config.form.submit_limit.total",
		},
		{
			name:   "total-negative",
			form:   map[string]any{"submit_limit": map[string]any{"total": -3}},
			member: "config.form.submit_limit.total",
		},
		{
			name: "window-inverted",
			form: map[string]any{"submit_limit": map[string]any{
				"opens_at": "2030-02-01T00:00:00Z", "closes_at": "2030-01-01T00:00:00Z",
			}},
			member: "config.form.submit_limit.closes_at",
		},
		{
			name:   "window-not-a-timestamp",
			form:   map[string]any{"submit_limit": map[string]any{"opens_at": "yesterday"}},
			member: "config.form.submit_limit.opens_at",
		},
		{
			name:   "unknown-limit-member",
			form:   map[string]any{"submit_limit": map[string]any{"per_day": 2}},
			member: "config.form.submit_limit.per_day",
		},
		{
			name:   "unknown-form-member",
			form:   map[string]any{"colour": "red"},
			member: "config.form.colour",
		},
		{
			name: "hint-too-long",
			form: map[string]any{"fields": []any{map[string]any{
				"field_id": f.note, "hint": strings.Repeat("很", 501),
			}}},
			member: "config.form.fields[0]",
		},
	}
	for _, c := range cases {
		res := h.createFormView(tableID, tenant, owner, c.form)
		if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
			t.Fatalf("%s = %d %s, want 422 validation.invalid", c.name, res.status, res.code())
		}
		if got := formDiagnostics(res); !containsString(got, c.member) {
			t.Fatalf("%s diagnostics = %v, want %s", c.name, got, c.member)
		}
		if c.field != "" {
			if got, _ := res.details()["field"].(string); got != c.field {
				t.Fatalf("%s details.field = %q, want %q", c.name, got, c.field)
			}
		}
	}

	// The same rules apply to a stored configuration: a field deleted from the
	// table cannot stay in the form, and the write is refused instead of
	// silently keeping a dangling entry.
	created := h.createFormView(tableID, tenant, owner, map[string]any{
		"fields": []any{map[string]any{"field_id": f.note}, map[string]any{"field_id": f.amount}},
	})
	if created.status != http.StatusCreated {
		t.Fatalf("create form view: %d %s", created.status, created.raw)
	}
	viewID := lastID(t, created)
	if err := h.Runtime.Data.DeleteField(h.ctx(tenant, owner), tableID, f.amount); err != nil {
		t.Fatalf("delete form field: %v", err)
	}
	dangling := h.patchForm(viewID, tenant, owner, map[string]any{
		"fields": []any{map[string]any{"field_id": f.note}, map[string]any{"field_id": f.amount}},
	})
	if dangling.status != http.StatusUnprocessableEntity {
		t.Fatalf("a deleted field must be refused: %d %s", dangling.status, dangling.raw)
	}
	if got := formDiagnostics(dangling); !containsString(got, "config.form.fields[1]") {
		t.Fatalf("diagnostics = %v, want the deleted entry", got)
	}
}

// TestFormConfigWriteRespectsTheViewVersion pins the optimistic lock of the
// form write: a stale version is a 409 view.version_conflict, the current one
// applies, and an absent one applies to the present state like the view PATCH.
func TestFormConfigWriteRespectsTheViewVersion(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	f := newFormFixture(t, h, tenant, owner, tableID)

	created := h.createFormView(tableID, tenant, owner, map[string]any{
		"fields": []any{map[string]any{"field_id": f.note}},
	})
	if created.status != http.StatusCreated {
		t.Fatalf("create form view: %d %s", created.status, created.raw)
	}
	viewID := lastID(t, created)

	stale := h.patchForm(viewID, tenant, owner, map[string]any{
		"version": 2, "fields": []any{map[string]any{"field_id": f.amount}},
	})
	if stale.status != http.StatusConflict || stale.code() != "view.version_conflict" {
		t.Fatalf("stale PATCH form = %d %s, want 409 view.version_conflict", stale.status, stale.code())
	}
	if got := h.getForm(viewID, tenant, owner); !equalStrings(formFieldIDs(got), []string{f.note}) {
		t.Fatalf("a refused write must not change the form: %v", formFieldIDs(got))
	}

	current := h.patchForm(viewID, tenant, owner, map[string]any{
		"version": 1, "fields": []any{map[string]any{"field_id": f.amount}},
	})
	if current.status != http.StatusOK {
		t.Fatalf("PATCH form with the current version = %d %s", current.status, current.raw)
	}
	if version, _ := h.getView(viewID, tenant, owner).body["version"].(float64); version != 2 {
		t.Fatalf("view version = %v, want 2", version)
	}
	applied := h.patchForm(viewID, tenant, owner, map[string]any{
		"fields": []any{map[string]any{"field_id": f.note}},
	})
	if applied.status != http.StatusOK {
		t.Fatalf("PATCH form without a version = %d %s", applied.status, applied.raw)
	}
	if version, _ := h.getView(viewID, tenant, owner).body["version"].(float64); version != 3 {
		t.Fatalf("view version = %v, want 3", version)
	}
}

// TestDeletedFormFieldDegradesAndIsRepairable pins the degradation rule of
// F-VEW-008/D2.9 for the form: a field deleted from the table is dropped from
// the form read with a warning (the record read reports it too), and a PATCH
// that drops the entry repairs the form.
func TestDeletedFormFieldDegradesAndIsRepairable(t *testing.T) {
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
			map[string]any{"field_id": f.amount},
		},
	})
	if created.status != http.StatusCreated {
		t.Fatalf("create form view: %d %s", created.status, created.raw)
	}
	viewID := lastID(t, created)
	if err := h.Runtime.Data.DeleteField(h.ctx(tenant, owner), tableID, f.amount); err != nil {
		t.Fatalf("delete form field: %v", err)
	}

	degraded := h.getForm(viewID, tenant, owner)
	if degraded.status != http.StatusOK {
		t.Fatalf("a deleted form field must not break the read: %d %s", degraded.status, degraded.raw)
	}
	if got := formFieldIDs(degraded); !equalStrings(got, []string{f.note}) {
		t.Fatalf("degraded form fields = %v, want [%s]", got, f.note)
	}
	warnings, _ := degraded.body["warnings"].([]any)
	if len(warnings) != 1 {
		t.Fatalf("form warnings = %v, want one for the deleted field", warnings)
	}
	warning, _ := warnings[0].(map[string]any)
	if warning["field"] != f.amount || warning["code"] != "view.field_deleted" {
		t.Fatalf("form warning = %v", warning)
	}

	// The record read of the same view reports the same degradation, because the
	// form section is one more configuration member the read resolves.
	page := h.viewRecords(viewID, tenant, owner, "")
	if page.status != http.StatusOK {
		t.Fatalf("records of a degraded form view = %d %s", page.status, page.raw)
	}
	found := false
	for _, item := range page.warnings() {
		entry, _ := item.(map[string]any)
		if entry["field"] == f.amount && entry["code"] == "view.field_deleted" {
			found = true
		}
	}
	if !found {
		t.Fatalf("records warnings = %v, want the deleted form field", page.warnings())
	}

	// PATCH replaces the whole section, so dropping the deleted entry repairs
	// the form and the warning disappears.
	repaired := h.patchForm(viewID, tenant, owner, map[string]any{
		"title":  "报名",
		"fields": []any{map[string]any{"field_id": f.note, "required": true}},
	})
	if repaired.status != http.StatusOK {
		t.Fatalf("repair form = %d %s", repaired.status, repaired.raw)
	}
	if _, present := repaired.body["warnings"]; present {
		t.Fatalf("a repaired form must not warn: %s", repaired.raw)
	}
}

// TestFormFieldReorderFollowsTheNewTableOrder pins the reorder rule of D2.8:
// reordering the table rewrites the form order, keeps the configured flags and
// appends a field the form never listed hidden, so a new column does not appear
// on a form nobody edited.
func TestFormFieldReorderFollowsTheNewTableOrder(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	f := newFormFixture(t, h, tenant, owner, tableID)

	created := h.createFormView(tableID, tenant, owner, map[string]any{
		"title": "报名",
		"fields": []any{map[string]any{
			"field_id": f.note, "required": true, "hint": "你的名字",
		}},
	})
	if created.status != http.StatusCreated {
		t.Fatalf("create form view: %d %s", created.status, created.raw)
	}
	viewID := lastID(t, created)
	newField := h.addField(tenant, owner, tableID, data.FieldInput{Name: "extra", Type: fieldtype.Text})

	ordered := make([]string, 0)
	for _, field := range h.fields(tenant, owner, tableID) {
		ordered = append(ordered, field.ID)
	}
	// Move the new field to the second position so the rewrite has to reorder,
	// not just append; the primary field keeps its locked first position.
	for i, id := range ordered {
		if id != newField.ID || i == 1 {
			continue
		}
		moved := append([]string{ordered[0], newField.ID}, ordered[1:i]...)
		ordered = append(moved, ordered[i+1:]...)
	}
	if _, err := h.Runtime.Data.ReorderFields(h.ctx(tenant, owner), tableID, ordered); err != nil {
		t.Fatalf("reorder fields: %v", err)
	}

	reordered := h.getForm(viewID, tenant, owner)
	if reordered.status != http.StatusOK {
		t.Fatalf("form after reorder = %d %s", reordered.status, reordered.raw)
	}
	if got := formFieldIDs(reordered); !equalStrings(got, ordered) {
		t.Fatalf("form order = %v, want %v", got, ordered)
	}
	byField := map[string]map[string]any{}
	for _, entry := range formFieldsOf(reordered) {
		id, _ := entry["field_id"].(string)
		byField[id] = entry
	}
	if required, _ := byField[f.note]["required"].(bool); !required {
		t.Fatalf("the configured required flag was lost: %v", byField[f.note])
	}
	if byField[f.note]["hint"] != "你的名字" {
		t.Fatalf("the configured hint was lost: %v", byField[f.note])
	}
	if hidden, _ := byField[newField.ID]["hidden"].(bool); !hidden {
		t.Fatalf("a field the form never listed must be appended hidden: %v", byField[newField.ID])
	}
	if reordered.body["title"] != "报名" {
		t.Fatalf("the form title was lost by the reorder: %v", reordered.body["title"])
	}
}
