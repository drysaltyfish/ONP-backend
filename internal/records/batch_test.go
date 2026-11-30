package records_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

func TestBatchCreate1000(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")

	items := make([]map[string]any, 0, 1000)
	for i := 0; i < 1000; i++ {
		items = append(items, map[string]any{"data": map[string]any{title.ID: fmt.Sprintf("row-%d", i)}})
	}
	res := h.post("/v1/tables/"+tableID+"/records:batchCreate", map[string]any{"records": items}, tenant, user)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	if res.body["succeeded"] != true || res.number("applied") != 1000 {
		t.Fatalf("succeeded=%v applied=%v", res.body["succeeded"], res.body["applied"])
	}
	results := res.list("results")
	if len(results) != 1000 {
		t.Fatalf("results = %d, want 1000", len(results))
	}
	for index, raw := range results {
		item, _ := raw.(map[string]any)
		if int(item["index"].(float64)) != index || item["status"] != "ok" || item["record"] == nil {
			t.Fatalf("result %d = %v", index, item)
		}
	}
	table := h.tableRow(tableID)
	if table.RecordCount != 1000 || table.Seq != 1000 {
		t.Fatalf("record_count=%d seq=%d, want 1000/1000", table.RecordCount, table.Seq)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1", tableID); got != 1000 {
		t.Fatalf("operations = %d, want 1000", got)
	}
	if got := h.countRows("SELECT count(*) FROM audit_logs WHERE action='record.create'"); got != 1000 {
		t.Fatalf("audit rows = %d, want 1000", got)
	}
}

func TestBatchCreateRollsBackAndReportsIndex(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	number := h.addField(tenant, user, tableID, data.FieldInput{Name: "数字", Type: fieldtype.Number})

	items := []map[string]any{
		{"data": map[string]any{title.ID: "one"}},
		{"data": map[string]any{title.ID: "two"}},
		{"data": map[string]any{title.ID: "three", number.ID: "not-a-number"}},
	}
	res := h.post("/v1/tables/"+tableID+"/records:batchCreate", map[string]any{"records": items}, tenant, user)
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	if res.details()["index"] != float64(2) {
		t.Fatalf("details.index = %v, want 2", res.details()["index"])
	}
	if errorsList, _ := res.details()["errors"].([]any); len(errorsList) != 1 {
		t.Fatalf("details.errors = %v", res.details()["errors"])
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("rolled-back batch left %d records", got)
	}
	if table := h.tableRow(tableID); table.Seq != 0 || table.RecordCount != 0 {
		t.Fatalf("counters changed: seq=%d count=%d", table.Seq, table.RecordCount)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("rolled-back batch left %d operations", got)
	}
}

func TestBatchUpdateVersionConflictRollsBack(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	first := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)
	second := h.mustCreate(tableID, map[string]any{title.ID: "b"}, tenant, user)

	items := []map[string]any{
		{"id": first.str("id"), "data": map[string]any{title.ID: "a2"}, "version": 1},
		{"id": second.str("id"), "data": map[string]any{title.ID: "b2"}, "version": 99},
	}
	res := h.post("/v1/tables/"+tableID+"/records:batchUpdate", map[string]any{"records": items}, tenant, user)
	if res.status != http.StatusConflict || res.code() != "record.version_conflict" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
	if res.details()["index"] != float64(1) {
		t.Fatalf("details.index = %v, want 1", res.details()["index"])
	}
	if got := h.recordData(first.str("id"))[title.ID]; got != "a" {
		t.Fatalf("first record changed to %v, want a", got)
	}
	if got := h.recordData(second.str("id"))[title.ID]; got != "b" {
		t.Fatalf("second record changed to %v, want b", got)
	}
}

func TestBatchUpdateSuccess(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	first := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)
	second := h.mustCreate(tableID, map[string]any{title.ID: "b"}, tenant, user)

	items := []map[string]any{
		{"id": first.str("id"), "data": map[string]any{title.ID: "a2"}, "version": 1},
		{"id": second.str("id"), "data": map[string]any{title.ID: "b2"}, "version": 1},
	}
	res := h.post("/v1/tables/"+tableID+"/records:batchUpdate", map[string]any{"records": items}, tenant, user)
	if res.status != http.StatusOK || res.number("applied") != 2 {
		t.Fatalf("status=%d applied=%v body %s", res.status, res.body["applied"], res.raw)
	}
	results := res.list("results")
	if len(results) != 2 {
		t.Fatalf("results = %d", len(results))
	}
	if got := h.recordData(first.str("id"))[title.ID]; got != "a2" {
		t.Fatalf("first = %v", got)
	}
	if got := h.recordData(second.str("id"))[title.ID]; got != "b2" {
		t.Fatalf("second = %v", got)
	}
}

func TestBatchDeleteDeduplicates(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	first := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)
	second := h.mustCreate(tableID, map[string]any{title.ID: "b"}, tenant, user)
	third := h.mustCreate(tableID, map[string]any{title.ID: "c"}, tenant, user)

	res := h.post("/v1/tables/"+tableID+"/records:batchDelete",
		map[string]any{"ids": []string{first.str("id"), first.str("id"), second.str("id")}}, tenant, user)
	if res.status != http.StatusOK || res.number("applied") != 2 {
		t.Fatalf("status=%d applied=%v body %s", res.status, res.body["applied"], res.raw)
	}
	if table := h.tableRow(tableID); table.RecordCount != 1 {
		t.Fatalf("record_count = %d, want 1", table.RecordCount)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1 AND deleted_at IS NOT NULL", tableID); got != 2 {
		t.Fatalf("deleted rows = %d, want 2", got)
	}
	if _, err := h.records.GetRecord(h.ctx(tenant, user), tableID, third.str("id")); err != nil {
		t.Fatalf("untouched record is missing: %v", err)
	}
}

func TestBatchSizeLimit(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	items := make([]map[string]any, 0, 1001)
	for i := 0; i < 1001; i++ {
		items = append(items, map[string]any{"data": map[string]any{title.ID: "x"}})
	}
	res := h.post("/v1/tables/"+tableID+"/records:batchCreate", map[string]any{"records": items}, tenant, user)
	if res.status != http.StatusUnprocessableEntity || res.code() != "limit.batch_size_exceeded" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("rejected batch created %d records", got)
	}
}

func TestRecordCountLimit(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	if _, err := h.config.SetTenantLimits(h.ctx(tenant, user),
		configsvc.Actor{UserID: user, TenantID: tenant, Scopes: []string{"tenant_admin"}}, tenant,
		map[string]int{"limit.record_count": 2}); err != nil {
		t.Fatalf("set tenant limits: %v", err)
	}
	for i := 0; i < 2; i++ {
		if res := h.createRecord(tableID, map[string]any{title.ID: "x"}, tenant, user); res.status != http.StatusCreated {
			t.Fatalf("create %d status = %d body %s", i, res.status, res.raw)
		}
	}
	res := h.createRecord(tableID, map[string]any{title.ID: "y"}, tenant, user)
	if res.status != http.StatusConflict || res.code() != "limit.record_count_exceeded" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 2 {
		t.Fatalf("records = %d, want 2", got)
	}
}
