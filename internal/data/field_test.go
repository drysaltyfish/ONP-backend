package data_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
)

func TestCreateEveryWritableFieldType(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")

	cases := []map[string]any{
		{"name": "文本", "type": "text"},
		{"name": "数字", "type": "number", "property": map[string]any{"precision": 2, "min": 0, "max": 100}},
		{"name": "单选", "type": "single_select", "options": []map[string]any{{"name": "A"}, {"name": "B"}}},
		{"name": "多选", "type": "multi_select", "options": []map[string]any{{"name": "A"}}},
		{"name": "日期", "type": "date", "property": map[string]any{"format": "datetime", "timezone": "Asia/Shanghai"}},
		{"name": "复选框", "type": "checkbox", "property": map[string]any{"default": true}},
		{"name": "人员", "type": "user", "property": map[string]any{"multiple": true}},
		{"name": "电话", "type": "phone"},
		{"name": "链接", "type": "url"},
		{"name": "自动编号", "type": "auto_number"},
	}
	for _, body := range cases {
		res := h.createField(tableID, tenantID, alice, body)
		if res.status != http.StatusCreated {
			t.Fatalf("create %v: %d %s", body["type"], res.status, res.raw)
		}
		if res.str("id") == "" || res.str("table_id") != tableID {
			t.Fatalf("field body: %s", res.raw)
		}
	}

	fields := h.get("/v1/tables/"+tableID+"/fields", tenantID, alice)
	items := fields.items()
	if len(items) != 15 {
		t.Fatalf("fields = %d, want 15 (5 default + 10 client-creatable)", len(items))
	}
	seen := map[string]bool{}
	for _, item := range items {
		seen[item["type"].(string)] = true
	}
	for _, want := range fieldtype.M1Types() {
		if !seen[string(want)] {
			t.Fatalf("field type %q missing from the table", want)
		}
	}

	// Index strategy per type.
	wanted := map[string]bool{
		"数字": true, "单选": true, "多选": true, "日期": true, "复选框": true, "人员": true,
		"自动编号": true, "文本": false, "电话": false, "链接": false,
	}
	for _, item := range items {
		name := item["name"].(string)
		expect, ok := wanted[name]
		if !ok {
			continue
		}
		index := "fidx_" + strings.ToLower(tableID) + "_" + strings.ToLower(item["id"].(string))
		if got := h.indexExists(t, index); got != expect {
			t.Fatalf("index for %s exists = %v, want %v", name, got, expect)
		}
	}
	if got := h.countRows(t, "SELECT count(*) FROM audit_logs WHERE action='field.create'"); got != 15 {
		t.Fatalf("field.create audit rows = %d, want 15", got)
	}
}

func TestFieldPropertyValidation(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")

	cases := []struct {
		name   string
		body   map[string]any
		detail string
	}{
		{"date format on number", map[string]any{"name": "n", "type": "number", "property": map[string]any{"format": "date"}}, "property.format"},
		{"precision out of range", map[string]any{"name": "n", "type": "number", "property": map[string]any{"precision": 7}}, "property.precision"},
		{"max length out of range", map[string]any{"name": "t", "type": "text", "property": map[string]any{"max_length": 0}}, "property.max_length"},
		{"select without options", map[string]any{"name": "s", "type": "single_select"}, "options"},
		{"duplicate option names", map[string]any{"name": "s", "type": "single_select", "options": []map[string]any{
			{"name": "Yes"}, {"name": "yes"},
		}}, "options[1].name"},
		{"options on text", map[string]any{"name": "t", "type": "text", "options": []map[string]any{{"name": "A"}}}, "options"},
		{"unknown type", map[string]any{"name": "x", "type": "attachment"}, "type"},
		{"missing name", map[string]any{"type": "text"}, "name"},
	}
	for _, tc := range cases {
		res := h.createField(tableID, tenantID, alice, tc.body)
		if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
			t.Fatalf("%s: %d %s", tc.name, res.status, res.raw)
		}
		fields, _ := res.details()["fields"].([]any)
		found := false
		for _, entry := range fields {
			diagnostic, _ := entry.(map[string]any)
			if diagnostic["field"] == tc.detail {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: diagnostics %v do not mention %s", tc.name, fields, tc.detail)
		}
	}
}

// A number field's decimal property values cross the wire as exact JSON
// numbers: decoding them through float64 would round the value before the
// field type can canonicalize it, so precision would silently change.
func TestNumberFieldKeepsExactDecimalProperty(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")

	res := h.createField(tableID, tenantID, alice, map[string]any{
		"name": "金额", "type": "number",
		"property": map[string]any{
			"precision": 2,
			"min":       json.Number("0.1"),
			"max":       json.Number("0.1234567890123456789"),
		},
	})
	if res.status != http.StatusCreated {
		t.Fatalf("create number field: %d %s", res.status, res.raw)
	}
	property, _ := res.body["property"].(map[string]any)
	if property["precision"] != float64(2) {
		t.Fatalf("precision = %v", property["precision"])
	}
	if property["min"] != "0.1" {
		t.Fatalf("min = %v, want 0.1", property["min"])
	}
	if property["max"] != "0.1234567890123456789" {
		t.Fatalf("max = %v, want 0.1234567890123456789", property["max"])
	}
}
func TestFieldFlagRules(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, fields := h.appTree(tenantID, alice, "Alpha")
	primaryID := fields[0]["id"].(string)

	cases := []struct {
		name string
		body map[string]any
		want int
		code string
	}{
		{"unique on multi select", map[string]any{"name": "m", "type": "multi_select", "unique": true,
			"options": []map[string]any{{"name": "A"}}}, http.StatusUnprocessableEntity, "validation.invalid"},
		{"unique on user", map[string]any{"name": "u", "type": "user", "unique": true}, http.StatusUnprocessableEntity, "validation.invalid"},
		{"system type creation", map[string]any{"name": "sys", "type": "created_time"}, http.StatusUnprocessableEntity, "field.readonly"},
	}
	for _, tc := range cases {
		res := h.createField(tableID, tenantID, alice, tc.body)
		if res.status != tc.want || res.code() != tc.code {
			t.Fatalf("%s: %d %s", tc.name, res.status, res.raw)
		}
	}

	patch := h.patch("/v1/tables/"+tableID+"/fields/"+primaryID, map[string]any{"unique": true}, tenantID, alice)
	if patch.status != http.StatusUnprocessableEntity || patch.code() != "validation.invalid" {
		t.Fatalf("unique on the primary field = %d %s", patch.status, patch.raw)
	}

	// The primary field only accepts text, number, date, phone and url. A
	// text-to-select conversion is whitelisted for an ordinary field but a
	// select cannot be the index column.
	toSelect := h.patch("/v1/tables/"+tableID+"/fields/"+primaryID, map[string]any{"type": "single_select",
		"options": []map[string]any{{"name": "A"}}}, tenantID, alice)
	if toSelect.status != http.StatusConflict || toSelect.code() != "field.type_mismatch" {
		t.Fatalf("primary field to select = %d %s", toSelect.status, toSelect.raw)
	}
	toCheckbox := h.patch("/v1/tables/"+tableID+"/fields/"+primaryID, map[string]any{"type": "checkbox"}, tenantID, alice)
	if toCheckbox.status != http.StatusConflict || toCheckbox.code() != "field.type_mismatch" {
		t.Fatalf("primary field to checkbox = %d %s", toCheckbox.status, toCheckbox.raw)
	}
	if got := h.auditCount(t, "field.convert"); got != 0 {
		t.Fatalf("refused conversions must not be audited: %d", got)
	}
}

func TestSystemFieldProtection(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, fields := h.appTree(tenantID, alice, "Alpha")
	createdTime := fieldByName(fields, "创建时间")
	if createdTime == nil {
		t.Fatalf("system field missing: %v", fields)
	}
	createdTimeID := createdTime["id"].(string)

	typePatch := h.patch("/v1/tables/"+tableID+"/fields/"+createdTimeID, map[string]any{"type": "text"}, tenantID, alice)
	if typePatch.status != http.StatusUnprocessableEntity || typePatch.code() != "field.readonly" {
		t.Fatalf("system field type change = %d %s", typePatch.status, typePatch.raw)
	}
	deleteRes := h.delete("/v1/tables/"+tableID+"/fields/"+createdTimeID, tenantID, alice)
	if deleteRes.status != http.StatusUnprocessableEntity || deleteRes.code() != "field.readonly" {
		t.Fatalf("system field delete = %d %s", deleteRes.status, deleteRes.raw)
	}
	// Renaming a system field is allowed (only its values are read-only).
	rename := h.patch("/v1/tables/"+tableID+"/fields/"+createdTimeID, map[string]any{"name": "创建于"}, tenantID, alice)
	if rename.status != http.StatusOK || rename.str("name") != "创建于" {
		t.Fatalf("system field rename = %d %s", rename.status, rename.raw)
	}
	if got := h.auditCount(t, "field.delete"); got != 0 {
		t.Fatalf("refused deletes must not be audited: %d", got)
	}
}

func TestFieldNameConflictAndLimit(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")

	if res := h.createField(tableID, tenantID, alice, map[string]any{"name": "Budget", "type": "text"}); res.status != http.StatusCreated {
		t.Fatalf("first field: %d %s", res.status, res.raw)
	}
	conflict := h.createField(tableID, tenantID, alice, map[string]any{"name": "budget", "type": "text"})
	if conflict.status != http.StatusConflict || conflict.code() != "field.name_conflict" {
		t.Fatalf("case-insensitive field conflict = %d %s", conflict.status, conflict.raw)
	}

	h.setTenantLimits(t, tenantID, map[string]int{"limit.field_count": 2})
	over := h.createField(tableID, tenantID, alice, map[string]any{"name": "Other", "type": "text"})
	if over.status != http.StatusConflict || over.code() != "limit.field_count_exceeded" {
		t.Fatalf("field quota = %d %s", over.status, over.raw)
	}
	if over.details()["limit"] != float64(2) {
		t.Fatalf("limit details = %v", over.details())
	}
}

func TestPrimaryFieldCannotBeDeleted(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, fields := h.appTree(tenantID, alice, "Alpha")
	primaryID := fields[0]["id"].(string)

	res := h.delete("/v1/tables/"+tableID+"/fields/"+primaryID, tenantID, alice)
	if res.status != http.StatusConflict || res.code() != "field.index_locked" {
		t.Fatalf("delete primary field = %d %s", res.status, res.raw)
	}
	if got := h.get("/v1/tables/"+tableID+"/fields", tenantID, alice); len(got.items()) != 5 {
		t.Fatalf("primary field must survive: %s", got.raw)
	}
}

func TestReorderFields(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, fields := h.appTree(tenantID, alice, "Alpha")
	ids := make([]string, 0, len(fields))
	for _, field := range fields {
		ids = append(ids, field["id"].(string))
	}
	primary := ids[0]

	// Moving the primary field is refused.
	moved := append([]string{}, ids...)
	moved[0], moved[1] = moved[1], moved[0]
	res := h.post("/v1/tables/"+tableID+"/fields/reorder", map[string]any{"field_ids": moved}, tenantID, alice)
	if res.status != http.StatusConflict || res.code() != "field.index_locked" {
		t.Fatalf("move primary = %d %s", res.status, res.raw)
	}

	// A complete permutation of the non-primary fields is accepted.
	reordered := append([]string{primary}, reverse(ids[1:])...)
	ok := h.post("/v1/tables/"+tableID+"/fields/reorder", map[string]any{"field_ids": reordered}, tenantID, alice)
	if ok.status != http.StatusOK {
		t.Fatalf("reorder: %d %s", ok.status, ok.raw)
	}
	listed := h.get("/v1/tables/"+tableID+"/fields", tenantID, alice)
	for index, item := range listed.items() {
		if item["position"] != float64(index) {
			t.Fatalf("position %d = %v", index, item["position"])
		}
		if item["id"] != reordered[index] {
			t.Fatalf("field %d = %v, want %s", index, item["id"], reordered[index])
		}
	}
	if got := h.auditCount(t, "field.reorder"); got != 1 {
		t.Fatalf("field.reorder audit rows = %d", got)
	}
	if events := h.hookEvents(); len(events) != 2 || events[1] != "fields.reordered:"+tableID {
		t.Fatalf("reorder hook events = %v", events)
	}

	// Missing, extra and duplicate IDs are rejected.
	for name, ids := range map[string][]string{
		"missing":   reordered[:len(reordered)-1],
		"extra":     append(append([]string{}, reordered...), "unknown"),
		"duplicate": append(append([]string{}, reordered...), reordered[1]),
	} {
		bad := h.post("/v1/tables/"+tableID+"/fields/reorder", map[string]any{"field_ids": ids}, tenantID, alice)
		if bad.status != http.StatusUnprocessableEntity || bad.code() != "validation.invalid" {
			t.Fatalf("%s permutation = %d %s", name, bad.status, bad.raw)
		}
	}
}

func reverse(ids []string) []string {
	out := make([]string, len(ids))
	for index, id := range ids {
		out[len(ids)-1-index] = id
	}
	return out
}

func TestFieldDeleteArchiveAndRestore(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "备注", "type": "text"})
	fieldID := created.str("id")
	first := h.record(tableID, tenantID, `{"`+fieldID+`":"第一条"}`)
	second := h.record(tableID, tenantID, `{"`+fieldID+`":"第二条"}`)
	if _, err := h.pool.Exec(context.Background(), "UPDATE tables SET field_count=2 WHERE id=$1", tableID); err != nil {
		t.Fatalf("seed field_count: %v", err)
	}

	if res := h.delete("/v1/tables/"+tableID+"/fields/"+fieldID, tenantID, alice); res.status != http.StatusNoContent {
		t.Fatalf("delete field: %d %s", res.status, res.raw)
	}
	if _, ok := h.recordData(t, first)[fieldID]; ok {
		t.Fatalf("deleted field key survived in the record")
	}
	if _, ok := h.recordData(t, second)[fieldID]; ok {
		t.Fatalf("deleted field key survived in the record")
	}
	if got := h.countRows(t, "SELECT count(*) FROM deleted_field_values WHERE table_id=$1", tableID); got != 2 {
		t.Fatalf("archived values = %d, want 2", got)
	}
	if got := h.countRows(t, "SELECT field_count FROM tables WHERE id=$1", tableID); got != 1 {
		t.Fatalf("field_count after delete = %d, want 1", got)
	}
	if h.indexExists(t, "fidx_"+strings.ToLower(tableID)+"_"+strings.ToLower(fieldID)) {
		t.Fatalf("index survived the delete")
	}
	if got := h.auditCount(t, "field.delete"); got != 1 {
		t.Fatalf("field.delete audit rows = %d", got)
	}

	restored := h.post("/v1/tables/"+tableID+"/fields/"+fieldID+"/restore", nil, tenantID, alice)
	if restored.status != http.StatusOK || restored.str("id") != fieldID {
		t.Fatalf("restore field: %d %s", restored.status, restored.raw)
	}
	if got := h.recordData(t, first)[fieldID]; got != "第一条" {
		t.Fatalf("restored value = %v", got)
	}
	if got := h.recordData(t, second)[fieldID]; got != "第二条" {
		t.Fatalf("restored value = %v", got)
	}
	if got := h.countRows(t, "SELECT field_count FROM tables WHERE id=$1", tableID); got != 2 {
		t.Fatalf("field_count after restore = %d, want 2", got)
	}
	if got := h.countRows(t, "SELECT count(*) FROM deleted_fields WHERE field_id=$1", fieldID); got != 0 {
		t.Fatalf("archive after restore = %d, want 0", got)
	}
	if got := h.auditCount(t, "field.restore"); got != 1 {
		t.Fatalf("field.restore audit rows = %d", got)
	}
}

func TestFieldRestoreWindowAndNameConflict(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "备注", "type": "text"})
	fieldID := created.str("id")
	h.delete("/v1/tables/"+tableID+"/fields/"+fieldID, tenantID, alice)

	// A new field took the name while the old one was archived.
	if res := h.createField(tableID, tenantID, alice, map[string]any{"name": "备注", "type": "text"}); res.status != http.StatusCreated {
		t.Fatalf("reuse the name: %d %s", res.status, res.raw)
	}
	conflict := h.post("/v1/tables/"+tableID+"/fields/"+fieldID+"/restore", nil, tenantID, alice)
	if conflict.status != http.StatusConflict || conflict.code() != "field.name_conflict" {
		t.Fatalf("restore with a taken name = %d %s", conflict.status, conflict.raw)
	}

	h.advance(31 * 24 * time.Hour)
	expired := h.post("/v1/tables/"+tableID+"/fields/"+fieldID+"/restore", nil, tenantID, alice)
	if expired.status != http.StatusNotFound {
		t.Fatalf("expired field restore = %d %s", expired.status, expired.raw)
	}
	if _, err := h.svc.PurgeExpired(context.Background()); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if got := h.countRows(t, "SELECT count(*) FROM deleted_fields"); got != 0 {
		t.Fatalf("archives after purge = %d", got)
	}
}

func TestFieldCreateRollsBackWithAuditAndCounter(t *testing.T) {
	h := newHarness(t, func(options *harnessOptions) {
		options.hooks.ValidateField = func(_ context.Context, _ pgx.Tx, _ data.Table, input data.FieldInput) error {
			if input.Name == "boom" {
				return errors.New("hook rejected the field")
			}
			return nil
		}
	})
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	auditBefore := h.countRows(t, "SELECT count(*) FROM audit_logs")

	failed := h.createField(tableID, tenantID, alice, map[string]any{"name": "boom", "type": "text"})
	if failed.status != http.StatusInternalServerError {
		t.Fatalf("hook failure must surface as internal.error: %d %s", failed.status, failed.raw)
	}
	if got := h.countRows(t, "SELECT count(*) FROM fields WHERE table_id=$1", tableID); got != 5 {
		t.Fatalf("fields after rollback = %d, want 5", got)
	}
	if got := h.countRows(t, "SELECT field_count FROM tables WHERE id=$1", tableID); got != 1 {
		t.Fatalf("field_count after rollback = %d, want 1", got)
	}
	if got := h.countRows(t, "SELECT count(*) FROM audit_logs"); got != auditBefore {
		t.Fatalf("audit rows after rollback = %d, want %d", got, auditBefore)
	}
}

func TestFieldOpsRequireTableManage(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	reader := h.user(tenantID, "reader")
	appID, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	h.bindRole(t, tenantID, appID, alice, policy.SystemRoleName(policy.SystemReader), policy.PrincipalUser, reader)

	if got := h.get("/v1/tables/"+tableID+"/fields", tenantID, reader); got.status != http.StatusOK {
		t.Fatalf("reader list fields = %d %s", got.status, got.raw)
	}
	denied := h.createField(tableID, tenantID, reader, map[string]any{"name": "x", "type": "text"})
	if denied.status != http.StatusForbidden || denied.code() != "perm.denied" {
		t.Fatalf("reader create field = %d %s", denied.status, denied.raw)
	}
	if got := h.delete("/v1/tables/"+tableID, tenantID, reader); got.status != http.StatusForbidden {
		t.Fatalf("reader delete table = %d %s", got.status, got.raw)
	}
	if got := h.countRows(t, "SELECT count(*) FROM fields WHERE table_id=$1", tableID); got != 5 {
		t.Fatalf("denied writes must not create fields: %d", got)
	}
}
