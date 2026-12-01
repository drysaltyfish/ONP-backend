package data_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

func optionID(t *testing.T, field map[string]any, name string) string {
	t.Helper()
	options, _ := field["options"].([]any)
	for _, raw := range options {
		option, _ := raw.(map[string]any)
		if option["name"] == name {
			return option["id"].(string)
		}
	}
	t.Fatalf("option %q not found in %v", name, field["options"])
	return ""
}

func TestTextToSelectCreatesOptionsAndRewritesValues(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "优先级", "type": "text"})
	fieldID := created.str("id")
	high := h.record(tableID, tenantID, `{"`+fieldID+`":"高"}`)
	low := h.record(tableID, tenantID, `{"`+fieldID+`":"低"}`)

	res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"type": "single_select"}, tenantID, alice)
	if res.status != http.StatusOK || res.str("type") != "single_select" {
		t.Fatalf("text -> single select: %d %s", res.status, res.raw)
	}
	options, _ := res.body["options"].([]any)
	if len(options) != 2 {
		t.Fatalf("auto-created options = %v", res.body["options"])
	}
	names := map[string]bool{}
	for _, raw := range options {
		option, _ := raw.(map[string]any)
		names[option["name"].(string)] = true
		if option["id"] == "" {
			t.Fatalf("option without id: %v", option)
		}
	}
	if !names["高"] || !names["低"] {
		t.Fatalf("auto-created option names = %v", names)
	}
	highID := optionID(t, res.body, "高")
	lowID := optionID(t, res.body, "低")
	if got := h.recordData(t, high)[fieldID]; got != highID {
		t.Fatalf("high value = %v, want %s", got, highID)
	}
	if got := h.recordData(t, low)[fieldID]; got != lowID {
		t.Fatalf("low value = %v, want %s", got, lowID)
	}
	index := "fidx_" + strings.ToLower(tableID) + "_" + strings.ToLower(fieldID)
	if !h.indexExists(t, index) {
		t.Fatalf("select field index missing")
	}
	if got := h.auditCount(t, "field.convert"); got != 1 {
		t.Fatalf("field.convert audit rows = %d", got)
	}

	// Converting through the API left the field usable: a new write with the
	// generated option id normalizes.
	if got := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"name": "优先级 2"}, tenantID, alice); got.status != http.StatusOK {
		t.Fatalf("rename after conversion: %d %s", got.status, got.raw)
	}
}

func TestSelectToTextConversion(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "级别", "type": "single_select",
		"options": []map[string]any{{"name": "高"}, {"name": "低"}}})
	fieldID := created.str("id")
	highID := optionID(t, created.body, "高")
	lowID := optionID(t, created.body, "低")
	high := h.record(tableID, tenantID, `{"`+fieldID+`":"`+highID+`"}`)
	low := h.record(tableID, tenantID, `{"`+fieldID+`":"`+lowID+`"}`)

	res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"type": "text"}, tenantID, alice)
	if res.status != http.StatusOK || res.str("type") != "text" {
		t.Fatalf("single select -> text: %d %s", res.status, res.raw)
	}
	if got := h.recordData(t, high)[fieldID]; got != "高" {
		t.Fatalf("high text = %v", got)
	}
	if got := h.recordData(t, low)[fieldID]; got != "低" {
		t.Fatalf("low text = %v", got)
	}
}

func TestNumberAndCheckboxToTextConversion(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")

	number := h.createField(tableID, tenantID, alice, map[string]any{"name": "金额", "type": "number",
		"property": map[string]any{"precision": 2}})
	numberRecord := h.record(tableID, tenantID, `{"`+number.str("id")+`":"1.50"}`)
	numberRes := h.patch("/v1/tables/"+tableID+"/fields/"+number.str("id"), map[string]any{"type": "text"}, tenantID, alice)
	if numberRes.status != http.StatusOK {
		t.Fatalf("number -> text: %d %s", numberRes.status, numberRes.raw)
	}
	if got := h.recordData(t, numberRecord)[number.str("id")]; got != "1.5" {
		t.Fatalf("number text = %v, want 1.5", got)
	}

	checkbox := h.createField(tableID, tenantID, alice, map[string]any{"name": "完成", "type": "checkbox"})
	checkboxRecord := h.record(tableID, tenantID, `{"`+checkbox.str("id")+`":true}`)
	checkboxRes := h.patch("/v1/tables/"+tableID+"/fields/"+checkbox.str("id"), map[string]any{"type": "text"}, tenantID, alice)
	if checkboxRes.status != http.StatusOK {
		t.Fatalf("checkbox -> text: %d %s", checkboxRes.status, checkboxRes.raw)
	}
	if got := h.recordData(t, checkboxRecord)[checkbox.str("id")]; got != "true" {
		t.Fatalf("checkbox text = %v", got)
	}
}

func TestConversionOutsideWhitelistIsRejected(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	number := h.createField(tableID, tenantID, alice, map[string]any{"name": "金额", "type": "number"})
	checkbox := h.createField(tableID, tenantID, alice, map[string]any{"name": "完成", "type": "checkbox"})

	cases := []struct {
		fieldID string
		body    map[string]any
	}{
		{number.str("id"), map[string]any{"type": "date"}},
		{checkbox.str("id"), map[string]any{"type": "number"}},
	}
	for _, tc := range cases {
		res := h.patch("/v1/tables/"+tableID+"/fields/"+tc.fieldID, tc.body, tenantID, alice)
		if res.status != http.StatusConflict || res.code() != "field.type_mismatch" {
			t.Fatalf("unsupported conversion = %d %s", res.status, res.raw)
		}
		if res.details()["from_type"] == nil || res.details()["to_type"] == nil {
			t.Fatalf("conversion details = %v", res.details())
		}
	}
	if got := h.auditCount(t, "field.convert"); got != 0 {
		t.Fatalf("refused conversions must not be audited: %d", got)
	}
}

func TestConversionFailureRollsBackEverything(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "级别", "type": "single_select",
		"options": []map[string]any{{"name": "高"}, {"name": "低"}}})
	fieldID := created.str("id")
	highID := optionID(t, created.body, "高")
	lowID := optionID(t, created.body, "低")
	h.record(tableID, tenantID, `{"`+fieldID+`":"`+highID+`"}`)
	lowRecord := h.record(tableID, tenantID, `{"`+fieldID+`":"`+lowID+`"}`)

	// Dropping the option still used by a record cannot succeed.
	res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{
		"options": []map[string]any{{"id": highID, "name": "高"}},
	}, tenantID, alice)
	if res.status != http.StatusConflict || res.code() != "field.type_mismatch" {
		t.Fatalf("option removal with live values = %d %s", res.status, res.raw)
	}
	recordIDs, _ := res.details()["record_ids"].([]any)
	if len(recordIDs) == 0 {
		t.Fatalf("conflict record ids missing: %v", res.details())
	}

	// The field definition and the stored values are untouched.
	fields := h.get("/v1/tables/"+tableID+"/fields", tenantID, alice)
	current := fieldByName(fields.items(), "级别")
	if options, _ := current["options"].([]any); len(options) != 2 {
		t.Fatalf("options after rollback = %v", current["options"])
	}
	if got := h.recordData(t, lowRecord)[fieldID]; got != lowID {
		t.Fatalf("value after rollback = %v, want %s", got, lowID)
	}
	if got := h.auditCount(t, "field.update"); got != 0 {
		t.Fatalf("rolled-back updates must not be audited: %d", got)
	}
}

func TestPropertyChangeRevalidatesStoredValues(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "备注", "type": "text"})
	fieldID := created.str("id")
	h.record(tableID, tenantID, `{"`+fieldID+`":"太长了"}`)

	res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{
		"property": map[string]any{"max_length": 2},
	}, tenantID, alice)
	if res.status != http.StatusConflict || res.code() != "field.type_mismatch" {
		t.Fatalf("shrinking max_length with longer values = %d %s", res.status, res.raw)
	}
	if len(res.details()["record_ids"].([]any)) == 0 {
		t.Fatalf("conflict record ids missing")
	}

	ok := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{
		"property": map[string]any{"max_length": 100},
	}, tenantID, alice)
	if ok.status != http.StatusOK {
		t.Fatalf("widening max_length = %d %s", ok.status, ok.raw)
	}
	property, _ := ok.body["property"].(map[string]any)
	if property["max_length"] != float64(100) {
		t.Fatalf("property = %v", property)
	}
}

func TestNumberPrecisionOnlyIncreases(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "金额", "type": "number",
		"property": map[string]any{"precision": 2}})

	shrink := h.patch("/v1/tables/"+tableID+"/fields/"+created.str("id"), map[string]any{
		"property": map[string]any{"precision": 1},
	}, tenantID, alice)
	if shrink.status != http.StatusConflict || shrink.code() != "field.type_mismatch" {
		t.Fatalf("precision decrease = %d %s", shrink.status, shrink.raw)
	}
	grow := h.patch("/v1/tables/"+tableID+"/fields/"+created.str("id"), map[string]any{
		"property": map[string]any{"precision": 4},
	}, tenantID, alice)
	if grow.status != http.StatusOK {
		t.Fatalf("precision increase = %d %s", grow.status, grow.raw)
	}
}

func TestDateTimeCannotDowngradeToDate(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "时刻", "type": "date",
		"property": map[string]any{"format": "datetime"}})
	res := h.patch("/v1/tables/"+tableID+"/fields/"+created.str("id"), map[string]any{
		"property": map[string]any{"format": "date"},
	}, tenantID, alice)
	if res.status != http.StatusConflict || res.code() != "field.type_mismatch" {
		t.Fatalf("datetime -> date = %d %s", res.status, res.raw)
	}
}

func TestUniqueBackfillRejectsDuplicatesThenFillsTheTable(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "编号", "type": "text"})
	fieldID := created.str("id")
	h.record(tableID, tenantID, `{"`+fieldID+`":"A"}`)
	duplicate := h.record(tableID, tenantID, `{"`+fieldID+`":"A"}`)

	conflict := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"unique": true}, tenantID, alice)
	if conflict.status != http.StatusConflict || conflict.code() != "validation.duplicate_value" {
		t.Fatalf("unique backfill with duplicates = %d %s", conflict.status, conflict.raw)
	}
	if conflict.details()["field"] != fieldID {
		t.Fatalf("duplicate details field = %v", conflict.details())
	}
	recordIDs, _ := conflict.details()["record_ids"].([]any)
	if len(recordIDs) != 2 {
		t.Fatalf("duplicate record ids = %v, want both records", recordIDs)
	}
	if got := h.countRows(t, "SELECT count(*) FROM record_unique_values WHERE field_id=$1", fieldID); got != 0 {
		t.Fatalf("unique rows after failed backfill = %d", got)
	}

	// Make the values distinct and retry.
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE records SET data = jsonb_set(data, ARRAY[$1], $2::jsonb) WHERE id=$3",
		fieldID, `"B"`, duplicate); err != nil {
		t.Fatalf("make distinct: %v", err)
	}
	ok := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"unique": true}, tenantID, alice)
	if ok.status != http.StatusOK || ok.body["unique"] != true {
		t.Fatalf("unique backfill = %d %s", ok.status, ok.raw)
	}
	if got := h.countRows(t, "SELECT count(*) FROM record_unique_values WHERE field_id=$1", fieldID); got != 2 {
		t.Fatalf("unique rows = %d, want 2", got)
	}

	// The helper table is the seam ticket 07 writes through: a duplicate
	// insert is refused by the database.
	inserted, err := data.InsertUniqueValue(context.Background(), h.pool, data.UniqueValue{
		TenantID: tenantID, TableID: tableID, FieldID: fieldID, RecordID: "another-record", Value: "A",
	})
	if err != nil {
		t.Fatalf("insert unique value: %v", err)
	}
	if inserted {
		t.Fatalf("a duplicated normalized value must not be inserted")
	}
	if got := h.auditCount(t, "field.update"); got != 1 {
		t.Fatalf("field.update audit rows = %d, want 1", got)
	}

	// Disabling the constraint clears the helper rows.
	off := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"unique": false}, tenantID, alice)
	if off.status != http.StatusOK {
		t.Fatalf("disable unique = %d %s", off.status, off.raw)
	}
	if got := h.countRows(t, "SELECT count(*) FROM record_unique_values WHERE field_id=$1", fieldID); got != 0 {
		t.Fatalf("unique rows after disable = %d", got)
	}
}

func TestUniqueNormalizesNumbersForComparison(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "金额", "type": "number",
		"property": map[string]any{"precision": 2}})
	fieldID := created.str("id")
	h.record(tableID, tenantID, `{"`+fieldID+`":"1.5"}`)
	h.record(tableID, tenantID, `{"`+fieldID+`":"1.50"}`)

	// 1.5 and 1.50 normalize to the same value, so enabling unique conflicts.
	res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"unique": true}, tenantID, alice)
	if res.status != http.StatusConflict || res.code() != "validation.duplicate_value" {
		t.Fatalf("numeric unique normalization = %d %s", res.status, res.raw)
	}
}

func TestTextToSelectRespectsOptionLimit(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "优先级", "type": "text"})
	fieldID := created.str("id")
	h.record(tableID, tenantID, `{"`+fieldID+`":"高"}`)
	h.record(tableID, tenantID, `{"`+fieldID+`":"低"}`)
	h.setTenantLimits(t, tenantID, map[string]int{"limit.option_count": 1})

	res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"type": "single_select"}, tenantID, alice)
	if res.status != http.StatusUnprocessableEntity || res.code() != "limit.option_count_exceeded" {
		t.Fatalf("option limit during conversion = %d %s", res.status, res.raw)
	}
	if got := h.countRows(t, "SELECT count(*) FROM fields WHERE id=$1 AND type='text'", fieldID); got != 1 {
		t.Fatalf("field must stay text after the rollback")
	}
}

func TestFieldCountTracksUserFieldsOnly(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")

	if got := h.countRows(t, "SELECT field_count FROM tables WHERE id=$1", tableID); got != 1 {
		t.Fatalf("initial field_count = %d, want 1 (system fields do not count)", got)
	}
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "数字", "type": "number"})
	if got := h.countRows(t, "SELECT field_count FROM tables WHERE id=$1", tableID); got != 2 {
		t.Fatalf("field_count after create = %d, want 2", got)
	}
	if got := h.get("/v1/tables/"+tableID, tenantID, alice).number("field_count"); got != 2 {
		t.Fatalf("detail field_count = %d, want 2", got)
	}
	h.delete("/v1/tables/"+tableID+"/fields/"+created.str("id"), tenantID, alice)
	if got := h.countRows(t, "SELECT field_count FROM tables WHERE id=$1", tableID); got != 1 {
		t.Fatalf("field_count after delete = %d, want 1", got)
	}
	h.post("/v1/tables/"+tableID+"/fields/"+created.str("id")+"/restore", nil, tenantID, alice)
	if got := h.countRows(t, "SELECT field_count FROM tables WHERE id=$1", tableID); got != 2 {
		t.Fatalf("field_count after restore = %d, want 2", got)
	}
}

func TestConversionKeepsTypeIndex(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "金额", "type": "number"})
	fieldID := created.str("id")
	index := "fidx_" + strings.ToLower(tableID) + "_" + strings.ToLower(fieldID)
	if !h.indexExists(t, index) {
		t.Fatalf("number index missing before conversion")
	}
	if res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"type": "text"}, tenantID, alice); res.status != http.StatusOK {
		t.Fatalf("number -> text: %d %s", res.status, res.raw)
	}
	if h.indexExists(t, index) {
		t.Fatalf("text fields must not keep an expression index")
	}
	if res := h.patch("/v1/tables/"+tableID+"/fields/"+fieldID, map[string]any{"type": "number", "property": map[string]any{"precision": 1}}, tenantID, alice); res.status != http.StatusConflict {
		t.Fatalf("text -> number must stay refused: %d %s", res.status, res.raw)
	}
}

// The service exposes the shared registry so ticket 07 normalizes and ticket
// 08 reads operators from the same declarations. The assembled graph installs
// the relation and computed field types during app.Build, so the production
// registry has three more types than the bare fieldtype defaults the old
// harness built: link (ticket 11), duplex_link (ticket 02) and lookup
// (ticket 09).
func TestServiceExposesTheTypeRegistry(t *testing.T) {
	h := newHarness(t)
	types := h.svc.Registry().Types()
	if len(types) != 17 {
		t.Fatalf("registry types = %d, want 17 (fieldtype defaults plus link, duplex_link and lookup)", len(types))
	}
	if !h.svc.Registry().SupportsOperator(fieldtype.Number, fieldtype.OpBetween) {
		t.Fatalf("number must support between")
	}
}
