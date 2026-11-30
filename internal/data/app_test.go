package data_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/policy"
)

func TestCreateAppSeedsDefaultData(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	userID := h.user(tenantID, "alice")

	res := h.post("/v1/apps", map[string]any{"name": "项目跟踪", "description": "第一版"}, tenantID, userID)
	if res.status != http.StatusCreated {
		t.Fatalf("create app: %d %s", res.status, res.raw)
	}
	appID := res.str("id")
	if appID == "" || res.str("tenant_id") != tenantID || res.str("name") != "项目跟踪" {
		t.Fatalf("unexpected app body: %s", res.raw)
	}
	if res.body["deleted_at"] != nil {
		t.Fatalf("a fresh app must not be deleted: %s", res.raw)
	}

	tables := h.get("/v1/apps/"+appID+"/tables", tenantID, userID)
	if tables.status != http.StatusOK {
		t.Fatalf("list tables: %d %s", tables.status, tables.raw)
	}
	items := tables.items()
	if len(items) != 1 {
		t.Fatalf("default tables = %d, want 1", len(items))
	}
	table := items[0]
	if table["name"] != data.DefaultTableName {
		t.Fatalf("default table name = %v", table["name"])
	}
	if table["seq"] != float64(0) || table["record_count"] != float64(0) {
		t.Fatalf("fresh table counters = %v", table)
	}
	if table["field_count"] != float64(1) {
		t.Fatalf("field_count = %v, want 1 (the primary field only)", table["field_count"])
	}

	fields := h.get("/v1/tables/"+table["id"].(string)+"/fields", tenantID, userID)
	if fields.status != http.StatusOK {
		t.Fatalf("list fields: %d %s", fields.status, fields.raw)
	}
	items = fields.items()
	if len(items) != 5 {
		t.Fatalf("default fields = %d, want 5: %s", len(items), fields.raw)
	}
	primary := items[0]
	if primary["is_primary"] != true || primary["type"] != "text" || primary["name"] != data.PrimaryFieldName {
		t.Fatalf("primary field = %v", primary)
	}
	if primary["position"] != float64(0) {
		t.Fatalf("primary position = %v", primary["position"])
	}
	wantSystem := []string{"created_time", "created_by", "updated_time", "updated_by"}
	for index, wantType := range wantSystem {
		got := items[index+1]
		if got["type"] != wantType {
			t.Fatalf("system field %d type = %v, want %s", index, got["type"], wantType)
		}
		if got["position"] != float64(index+1) {
			t.Fatalf("system field %d position = %v", index, got["position"])
		}
	}

	if got := h.countRows(t, "SELECT count(*) FROM roles WHERE app_id=$1", appID); got != 4 {
		t.Fatalf("seeded roles = %d, want 4", got)
	}
	owners := h.countRows(t, `SELECT count(*) FROM role_bindings b JOIN roles r ON r.id=b.role_id
		WHERE b.app_id=$1 AND r.system AND r.name=$2 AND b.principal_type='user' AND b.principal_id=$3
		AND b.resource_type='app' AND b.resource_id=$1`, appID, policy.SystemRoleName(policy.SystemOwner), userID)
	if owners != 1 {
		t.Fatalf("owner bindings = %d, want 1", owners)
	}

	if got := h.auditCount(t, "app.create"); got != 1 {
		t.Fatalf("app.create audit rows = %d, want 1", got)
	}
	if got := h.auditCount(t, "table.create"); got != 1 {
		t.Fatalf("table.create audit rows = %d, want 1", got)
	}
	if got := h.auditCount(t, "field.create"); got != 5 {
		t.Fatalf("field.create audit rows = %d, want 5", got)
	}
	events := h.hookEvents()
	if len(events) != 1 || events[0] != "table.created:"+table["id"].(string) {
		t.Fatalf("table-created hook events = %v", events)
	}
}

func TestAppListFiltersByVisibility(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	bob := h.user(tenantID, "bob")

	appID := h.createApp(tenantID, alice, "Alice 的应用")

	mine := h.get("/v1/apps", tenantID, alice)
	if mine.status != http.StatusOK {
		t.Fatalf("list as alice: %d %s", mine.status, mine.raw)
	}
	if len(mine.items()) != 1 || mine.items()[0]["id"] != appID {
		t.Fatalf("alice apps = %s", mine.raw)
	}
	if mine.body["total"] != float64(1) {
		t.Fatalf("alice total = %v", mine.body["total"])
	}

	others := h.get("/v1/apps", tenantID, bob)
	if others.status != http.StatusOK {
		t.Fatalf("list as bob: %d %s", others.status, others.raw)
	}
	if len(others.items()) != 0 || others.body["total"] != float64(0) {
		t.Fatalf("bob must not see alice's app: %s", others.raw)
	}

	detail := h.get("/v1/apps/"+appID, tenantID, bob)
	if detail.status != http.StatusNotFound {
		t.Fatalf("unreadable app detail = %d, want 404: %s", detail.status, detail.raw)
	}
	if detail.code() != "resource.not_found" {
		t.Fatalf("unreadable app code = %q", detail.code())
	}
}

func TestAppUpdateAndNameConflict(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID := h.createApp(tenantID, alice, "Alpha")
	h.createApp(tenantID, alice, "Beta")

	patch := h.patch("/v1/apps/"+appID, map[string]any{"name": "Alpha 2", "description": "描述"}, tenantID, alice)
	if patch.status != http.StatusOK || patch.str("name") != "Alpha 2" {
		t.Fatalf("update app: %d %s", patch.status, patch.raw)
	}
	if patch.body["description"] != "描述" {
		t.Fatalf("description = %v", patch.body["description"])
	}

	conflict := h.post("/v1/apps", map[string]any{"name": "alpha 2"}, tenantID, alice)
	if conflict.status != http.StatusConflict || conflict.code() != "app.name_conflict" {
		t.Fatalf("case-insensitive app name conflict = %d %s", conflict.status, conflict.raw)
	}

	cleared := h.patch("/v1/apps/"+appID, map[string]any{"description": nil}, tenantID, alice)
	if cleared.status != http.StatusOK || cleared.body["description"] != nil {
		t.Fatalf("explicit null must clear the description: %d %s", cleared.status, cleared.raw)
	}
	if got := h.auditCount(t, "app.update"); got != 2 {
		t.Fatalf("app.update audit rows = %d, want 2", got)
	}
}

func TestAppSoftDeleteAndRestore(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID := h.createApp(tenantID, alice, "Alpha")

	deleted := h.delete("/v1/apps/"+appID, tenantID, alice)
	if deleted.status != http.StatusNoContent {
		t.Fatalf("delete app: %d %s", deleted.status, deleted.raw)
	}
	if got := h.get("/v1/apps/"+appID, tenantID, alice); got.status != http.StatusNotFound {
		t.Fatalf("deleted app detail = %d, want 404", got.status)
	}
	if got := h.get("/v1/apps", tenantID, alice); len(got.items()) != 0 {
		t.Fatalf("deleted app must not be listed: %s", got.raw)
	}
	if got := h.auditCount(t, "app.delete"); got != 1 {
		t.Fatalf("app.delete audit rows = %d", got)
	}

	restored := h.post("/v1/apps/"+appID+"/restore", nil, tenantID, alice)
	if restored.status != http.StatusOK || restored.str("id") != appID {
		t.Fatalf("restore app: %d %s", restored.status, restored.raw)
	}
	if restored.body["deleted_at"] != nil {
		t.Fatalf("restored app still deleted: %s", restored.raw)
	}
	if got := h.get("/v1/apps/"+appID, tenantID, alice); got.status != http.StatusOK {
		t.Fatalf("restored app detail = %d", got.status)
	}
	if got := h.get("/v1/apps", tenantID, alice); len(got.items()) != 1 {
		t.Fatalf("restored app must be listed: %s", got.raw)
	}
	// The default table of the restored app is accessible again.
	tables := h.get("/v1/apps/"+appID+"/tables", tenantID, alice)
	if tables.status != http.StatusOK || len(tables.items()) != 1 {
		t.Fatalf("restored app tables: %d %s", tables.status, tables.raw)
	}
	if got := h.auditCount(t, "app.restore"); got != 1 {
		t.Fatalf("app.restore audit rows = %d", got)
	}
	// Repeated restore is idempotent.
	if again := h.post("/v1/apps/"+appID+"/restore", nil, tenantID, alice); again.status != http.StatusOK {
		t.Fatalf("idempotent restore = %d %s", again.status, again.raw)
	}
}

func TestAppRestoreWindowAndPurge(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	h.record(tableID, tenantID, "{}")
	h.delete("/v1/apps/"+appID, tenantID, alice)

	h.advance(31 * 24 * time.Hour)
	if got := h.post("/v1/apps/"+appID+"/restore", nil, tenantID, alice); got.status != http.StatusNotFound {
		t.Fatalf("expired restore = %d, want 404: %s", got.status, got.raw)
	}
	stats, err := h.svc.PurgeExpired(context.Background())
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if stats.Apps != 1 {
		t.Fatalf("purged apps = %d, want 1", stats.Apps)
	}
	for _, table := range []string{"apps", "tables", "fields", "records", "roles", "role_bindings"} {
		if got := h.countRows(t, "SELECT count(*) FROM "+table); got != 0 {
			t.Fatalf("%s rows after purge = %d, want 0", table, got)
		}
	}
}

func TestAppQuota(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	h.setTenantLimits(t, tenantID, map[string]int{"limit.app_count": 1})
	h.createApp(tenantID, alice, "Alpha")

	over := h.post("/v1/apps", map[string]any{"name": "Beta"}, tenantID, alice)
	if over.status != http.StatusConflict || over.code() != "limit.app_count_exceeded" {
		t.Fatalf("app quota = %d %s", over.status, over.raw)
	}
	// details.current is the prospective count after the rejected creation,
	// matching configsvc.Limits.CheckAdd.
	details := over.details()
	if details["current"] != float64(2) || details["limit"] != float64(1) {
		t.Fatalf("limit details = %v", details)
	}
}

func TestAppCreatePolicy(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	member := h.user(tenantID, "member")
	admin := h.user(tenantID, "admin", "tenant_admin")
	h.setAppCreatePolicy(t, tenantID, "tenant_admins")

	denied := h.post("/v1/apps", map[string]any{"name": "Alpha"}, tenantID, member)
	if denied.status != http.StatusForbidden || denied.code() != "scope.insufficient" {
		t.Fatalf("member create under tenant_admins = %d %s", denied.status, denied.raw)
	}
	allowed := h.post("/v1/apps", map[string]any{"name": "Alpha"}, tenantID, admin, "tenant_admin")
	if allowed.status != http.StatusCreated {
		t.Fatalf("tenant admin create = %d %s", allowed.status, allowed.raw)
	}

	h.setAppCreatePolicy(t, tenantID, "all_members")
	if got := h.post("/v1/apps", map[string]any{"name": "Beta"}, tenantID, member); got.status != http.StatusCreated {
		t.Fatalf("member create under all_members = %d %s", got.status, got.raw)
	}
}

func TestAppCrossTenantIsNotFound(t *testing.T) {
	h := newHarness(t)
	tenantA := h.tenant("alpha")
	tenantB := h.tenant("beta")
	alice := h.user(tenantA, "alice")
	mallory := h.user(tenantB, "mallory")
	appID := h.createApp(tenantA, alice, "Alpha")

	for _, res := range []apiResponse{
		h.get("/v1/apps/"+appID, tenantB, mallory),
		h.get("/v1/apps/"+appID+"/tables", tenantB, mallory),
		h.patch("/v1/apps/"+appID, map[string]any{"name": "hijacked"}, tenantB, mallory),
		h.delete("/v1/apps/"+appID, tenantB, mallory),
		h.post("/v1/apps/"+appID+"/restore", nil, tenantB, mallory),
	} {
		if res.status != http.StatusNotFound {
			t.Fatalf("cross-tenant access = %d, want 404: %s", res.status, res.raw)
		}
	}
}

func TestCreateAppIsIdempotent(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")

	first := h.do(request{
		method: http.MethodPost, path: "/v1/apps", body: map[string]any{"name": "Alpha"},
		tenant: tenantID, user: alice, headers: map[string]string{"Idempotency-Key": "key-alpha"},
	})
	if first.status != http.StatusCreated {
		t.Fatalf("first create = %d %s", first.status, first.raw)
	}
	second := h.do(request{
		method: http.MethodPost, path: "/v1/apps", body: map[string]any{"name": "Alpha"},
		tenant: tenantID, user: alice, headers: map[string]string{"Idempotency-Key": "key-alpha"},
	})
	if second.status != http.StatusCreated {
		t.Fatalf("replayed create = %d %s", second.status, second.raw)
	}
	if second.str("id") != first.str("id") {
		t.Fatalf("replay returned a different app: %s vs %s", second.raw, first.raw)
	}
	if second.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay header missing: %v", second.header)
	}
	if got := h.countRows(t, "SELECT count(*) FROM apps"); got != 1 {
		t.Fatalf("apps after replay = %d, want 1", got)
	}
	if got := h.countRows(t, "SELECT count(*) FROM tables"); got != 1 {
		t.Fatalf("tables after replay = %d, want 1", got)
	}
}

func TestUsageCounters(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	_, tableID, _ := h.appTree(tenantID, alice, "Alpha")
	h.record(tableID, tenantID, "{}")
	if _, err := h.pool.Exec(context.Background(), "UPDATE tables SET record_count=1 WHERE id=$1", tableID); err != nil {
		t.Fatalf("set record count: %v", err)
	}
	usage, err := h.svc.Usage(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if usage.Apps != 1 || usage.Tables != 1 || usage.Records != 1 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestCheckersSeams(t *testing.T) {
	h := newHarness(t)
	tenantID := h.tenant("acme")
	alice := h.user(tenantID, "alice")
	appID, tableID, fields := h.appTree(tenantID, alice, "Alpha")
	checkers := data.NewCheckers(h.pool)
	ctx := context.Background()

	fieldID := fields[0]["id"].(string)
	missing, err := checkers.MissingFields(ctx, h.pool, tenantID, tableID, []string{fieldID, "missing-field"})
	if err != nil {
		t.Fatalf("missing fields: %v", err)
	}
	if len(missing) != 1 || missing[0] != "missing-field" {
		t.Fatalf("missing fields = %v", missing)
	}
	appOK, err := checkers.Exists(ctx, h.pool, tenantID, appID, "app", appID)
	if err != nil || !appOK {
		t.Fatalf("app exists = %v, %v", appOK, err)
	}
	tableOK, err := checkers.Exists(ctx, h.pool, tenantID, appID, "table", tableID)
	if err != nil || !tableOK {
		t.Fatalf("table exists = %v, %v", tableOK, err)
	}
	tableWrongApp, err := checkers.Exists(ctx, h.pool, tenantID, "other-app", "table", tableID)
	if err != nil || tableWrongApp {
		t.Fatalf("table under another app must not exist: %v, %v", tableWrongApp, err)
	}
}
