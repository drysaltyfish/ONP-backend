package data_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
)

// fieldByName returns the field payload with the given name.
func fieldByName(items []map[string]any, name string) map[string]any {
	for _, item := range items {
		if item["name"] == name {
			return item
		}
	}
	return nil
}

func TestCreateTableWithInitialFields(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID := h.createApp(tenantID, alice, "Alpha")

	res := h.createTable(appID, tenantID, alice, "预算表", []map[string]any{
		{"name": "预算", "type": "number", "property": map[string]any{"precision": 2}},
		{"name": "状态", "type": "single_select", "options": []map[string]any{
			{"name": "进行中", "color": "blue"}, {"name": "已完成"},
		}},
	})
	if res.status != http.StatusCreated {
		t.Fatalf("create table: %d %s", res.status, res.raw)
	}
	tableID := res.str("id")
	if res.str("name") != "预算表" || res.str("app_id") != appID {
		t.Fatalf("table body: %s", res.raw)
	}
	if res.body["field_count"] != float64(3) {
		t.Fatalf("field_count = %v, want 3 (primary + two initial fields)", res.body["field_count"])
	}

	fields := h.get("/v1/tables/"+tableID+"/fields", tenantID, alice)
	if fields.status != http.StatusOK {
		t.Fatalf("list fields: %d %s", fields.status, fields.raw)
	}
	items := fields.items()
	if len(items) != 7 {
		t.Fatalf("fields = %d, want 7 (5 default + 2 initial)", len(items))
	}
	for index, item := range items {
		if item["position"] != float64(index) {
			t.Fatalf("field %d position = %v", index, item["position"])
		}
	}
	budget := fieldByName(items, "预算")
	if budget == nil || budget["type"] != "number" {
		t.Fatalf("budget field = %v", budget)
	}
	property, _ := budget["property"].(map[string]any)
	if property["precision"] != float64(2) {
		t.Fatalf("number property = %v", property)
	}
	status := fieldByName(items, "状态")
	options, _ := status["options"].([]any)
	if len(options) != 2 {
		t.Fatalf("select options = %v", options)
	}
	first, _ := options[0].(map[string]any)
	if first["id"] == "" || first["name"] != "进行中" || first["color"] != "blue" {
		t.Fatalf("option = %v", first)
	}

	// The number field gets an expression index, the primary text field does not.
	numberID := budget["id"].(string)
	if !h.indexExists(t, "fidx_"+strings.ToLower(tableID)+"_"+strings.ToLower(numberID)) {
		t.Fatalf("number field index missing")
	}
	primaryID := items[0]["id"].(string)
	if h.indexExists(t, "fidx_"+strings.ToLower(tableID)+"_"+strings.ToLower(primaryID)) {
		t.Fatalf("text field must not be indexed in M1")
	}

	if got := h.auditCount(t, "table.create"); got != 2 {
		t.Fatalf("table.create audit rows = %d, want 2", got)
	}
	events := h.hookEvents()
	if len(events) != 2 {
		t.Fatalf("table-created hook events = %v", events)
	}
}

func TestTableNameConflictIsCaseInsensitive(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID := h.createApp(tenantID, alice, "Alpha")

	if res := h.createTable(appID, tenantID, alice, "Data", nil); res.status != http.StatusCreated {
		t.Fatalf("first table: %d %s", res.status, res.raw)
	}
	conflict := h.createTable(appID, tenantID, alice, "data", nil)
	if conflict.status != http.StatusConflict || conflict.code() != "table.name_conflict" {
		t.Fatalf("case-insensitive table conflict = %d %s", conflict.status, conflict.raw)
	}
	// The reserved default table name can no longer be used either.
	defaultConflict := h.createTable(appID, tenantID, alice, data.DefaultTableName, nil)
	if defaultConflict.status != http.StatusConflict {
		t.Fatalf("default table name conflict = %d %s", defaultConflict.status, defaultConflict.raw)
	}
}

func TestTableQuota(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	h.setTenantLimits(t, tenantID, map[string]int{"limit.table_count": 1})
	appID := h.createApp(tenantID, alice, "Alpha")

	over := h.createTable(appID, tenantID, alice, "Second", nil)
	if over.status != http.StatusConflict || over.code() != "limit.table_count_exceeded" {
		t.Fatalf("table quota = %d %s", over.status, over.raw)
	}
	if over.details()["limit"] != float64(1) {
		t.Fatalf("limit details = %v", over.details())
	}
}

func TestTableDeleteAndRestorePreservesData(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID, tableID, _ := h.appTree(tenantID, alice, "Alpha")

	created := h.createField(tableID, tenantID, alice, map[string]any{"name": "备注", "type": "text"})
	if created.status != http.StatusCreated {
		t.Fatalf("create field: %d %s", created.status, created.raw)
	}
	fieldID := created.str("id")
	recordID := h.record(tableID, tenantID, `{"`+fieldID+`":"保留我"}`)
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE tables SET seq=7, record_count=1, auto_number_seq=3 WHERE id=$1", tableID); err != nil {
		t.Fatalf("seed counters: %v", err)
	}

	if res := h.delete("/v1/tables/"+tableID, tenantID, alice); res.status != http.StatusNoContent {
		t.Fatalf("delete table: %d %s", res.status, res.raw)
	}
	if got := h.get("/v1/tables/"+tableID, tenantID, alice); got.status != http.StatusNotFound {
		t.Fatalf("deleted table detail = %d, want 404", got.status)
	}
	if got := h.get("/v1/apps/"+appID+"/tables", tenantID, alice); len(got.items()) != 0 {
		t.Fatalf("deleted table must not be listed: %s", got.raw)
	}
	if got := h.auditCount(t, "table.delete"); got != 1 {
		t.Fatalf("table.delete audit rows = %d", got)
	}

	restored := h.post("/v1/tables/"+tableID+"/restore", nil, tenantID, alice)
	if restored.status != http.StatusOK {
		t.Fatalf("restore table: %d %s", restored.status, restored.raw)
	}
	if restored.body["seq"] != float64(7) || restored.body["record_count"] != float64(1) {
		t.Fatalf("restored counters = %s", restored.raw)
	}
	if restored.body["field_count"] != float64(2) {
		t.Fatalf("restored field_count = %v", restored.body["field_count"])
	}
	fields := h.get("/v1/tables/"+tableID+"/fields", tenantID, alice)
	if len(fields.items()) != 6 {
		t.Fatalf("restored fields = %d, want 6", len(fields.items()))
	}
	if got := h.recordData(t, recordID)[fieldID]; got != "保留我" {
		t.Fatalf("record value after restore = %v", got)
	}
	if got := h.get("/v1/apps/"+appID+"/tables", tenantID, alice); len(got.items()) != 1 {
		t.Fatalf("restored table must be listed: %s", got.raw)
	}
}

func TestTableOfDeletedAppIsInaccessible(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID, tableID, _ := h.appTree(tenantID, alice, "Alpha")

	if res := h.delete("/v1/apps/"+appID, tenantID, alice); res.status != http.StatusNoContent {
		t.Fatalf("delete app: %d %s", res.status, res.raw)
	}
	if got := h.get("/v1/tables/"+tableID, tenantID, alice); got.status != http.StatusNotFound {
		t.Fatalf("table of a deleted app = %d, want 404", got.status)
	}
	if got := h.get("/v1/tables/"+tableID+"/fields", tenantID, alice); got.status != http.StatusNotFound {
		t.Fatalf("fields of a deleted app table = %d, want 404", got.status)
	}
	if got := h.post("/v1/tables/"+tableID+"/restore", nil, tenantID, alice); got.status != http.StatusNotFound {
		t.Fatalf("restore under a deleted app = %d, want 404", got.status)
	}

	h.post("/v1/apps/"+appID+"/restore", nil, tenantID, alice)
	if got := h.get("/v1/tables/"+tableID, tenantID, alice); got.status != http.StatusOK {
		t.Fatalf("table after app restore = %d %s", got.status, got.raw)
	}
}

func TestTableRestoreWindowAndPurge(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	h.record(tableID, tenantID, "{}")
	h.delete("/v1/tables/"+tableID, tenantID, alice)

	h.advance(31 * 24 * time.Hour)
	if got := h.post("/v1/tables/"+tableID+"/restore", nil, tenantID, alice); got.status != http.StatusNotFound {
		t.Fatalf("expired table restore = %d, want 404: %s", got.status, got.raw)
	}
	stats, err := h.svc.PurgeExpired(context.Background())
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if stats.Tables != 1 {
		t.Fatalf("purged tables = %d, want 1", stats.Tables)
	}
	if got := h.countRows(t, "SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("records after purge = %d", got)
	}
	if got := h.countRows(t, "SELECT count(*) FROM fields WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("fields after purge = %d", got)
	}
	// The application itself survives; only the table was past its window.
	if got := h.get("/v1/apps/"+appID, tenantID, alice); got.status != http.StatusOK {
		t.Fatalf("app must survive a table purge: %d", got.status)
	}
}

func TestTableRenameAndCrossTenant(t *testing.T) {
	h := newHarness(t)
	tenantA := h.tenant("alpha")
	tenantB := h.tenant("beta")
	alice := h.user(tenantA, "alice")
	mallory := h.user(tenantB, "mallory")
	appID, tableID, _ := h.appTree(tenantA, alice, "Alpha")

	renamed := h.patch("/v1/tables/"+tableID, map[string]any{"name": "改名"}, tenantA, alice)
	if renamed.status != http.StatusOK || renamed.str("name") != "改名" {
		t.Fatalf("rename table: %d %s", renamed.status, renamed.raw)
	}
	second := h.createTable(appID, tenantA, alice, "Other", nil)
	if second.status != http.StatusCreated {
		t.Fatalf("create second table: %d %s", second.status, second.raw)
	}
	conflict := h.patch("/v1/tables/"+tableID, map[string]any{"name": "Other"}, tenantA, alice)
	if conflict.status != http.StatusConflict || conflict.code() != "table.name_conflict" {
		t.Fatalf("rename conflict = %d %s", conflict.status, conflict.raw)
	}

	for _, res := range []apiResponse{
		h.get("/v1/tables/"+tableID, tenantB, mallory),
		h.patch("/v1/tables/"+tableID, map[string]any{"name": "hijacked"}, tenantB, mallory),
		h.delete("/v1/tables/"+tableID, tenantB, mallory),
		h.get("/v1/tables/"+tableID+"/fields", tenantB, mallory),
		h.post("/v1/tables/"+tableID+"/fields", map[string]any{"name": "x", "type": "text"}, tenantB, mallory),
	} {
		if res.status != http.StatusNotFound {
			t.Fatalf("cross-tenant table access = %d, want 404: %s", res.status, res.raw)
		}
	}
}

func TestCreateTableIsIdempotent(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID := h.createApp(tenantID, alice, "Alpha")
	body := map[string]any{"name": "Idem"}
	path := "/v1/apps/" + appID + "/tables"
	first := h.do(request{method: http.MethodPost, path: path, body: body, tenant: tenantID, user: alice,
		headers: map[string]string{"Idempotency-Key": "key-table"}})
	if first.status != http.StatusCreated {
		t.Fatalf("first table: %d %s", first.status, first.raw)
	}
	second := h.do(request{method: http.MethodPost, path: path, body: body, tenant: tenantID, user: alice,
		headers: map[string]string{"Idempotency-Key": "key-table"}})
	if second.status != http.StatusCreated || second.str("id") != first.str("id") {
		t.Fatalf("replayed table create = %d %s", second.status, second.raw)
	}
	if got := h.countRows(t, "SELECT count(*) FROM tables WHERE app_id=$1 AND name='Idem'", appID); got != 1 {
		t.Fatalf("tables after replay = %d, want 1", got)
	}
}
