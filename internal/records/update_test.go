package records_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

func TestUpdateRequiresVersion(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)

	res := h.patch("/v1/tables/"+tableID+"/records/"+record.str("id"),
		map[string]any{"data": map[string]any{title.ID: "b"}}, tenant, user)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
	if fields := diagFields(res.details()); len(fields) != 1 || fields[0] != "version" {
		t.Fatalf("details.fields = %v, want [version]", fields)
	}
}

func TestUpdateVersionConflictCarriesCurrentState(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "first"}, tenant, user)
	id := record.str("id")

	stale := int64(99)
	res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "second"}, "version": stale}, tenant, user)
	if res.status != http.StatusConflict || res.code() != "record.version_conflict" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
	if res.details()["current_version"] != float64(1) {
		t.Fatalf("current_version = %v", res.details()["current_version"])
	}
	current, _ := res.details()["current"].(map[string]any)
	if current == nil {
		t.Fatalf("details.current missing: %s", res.raw)
	}
	if cellData, _ := current["data"].(map[string]any); cellData[title.ID] != "first" {
		t.Fatalf("details.current.data = %v", current["data"])
	}
	if got := h.recordData(id)[title.ID]; got != "first" {
		t.Fatalf("record was overwritten: %v", got)
	}
}

func TestUpdateBumpsVersionOnceAndKeepsUnsubmittedFields(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	note := h.addField(tenant, user, tableID, data.FieldInput{Name: "备注", Type: fieldtype.Text})
	record := h.mustCreate(tableID, map[string]any{title.ID: "a", note.ID: "keep"}, tenant, user)
	id := record.str("id")

	res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "b"}, "version": 1}, tenant, user)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	if res.number("version") != 2 {
		t.Fatalf("version = %d, want 2", res.number("version"))
	}
	cellData := res.obj("data")
	if cellData[title.ID] != "b" {
		t.Fatalf("title = %v", cellData[title.ID])
	}
	if cellData[note.ID] != "keep" {
		t.Fatalf("unsubmitted field changed: %v", cellData[note.ID])
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1 AND kind='cell_write'", tableID); got != 3 {
		// two cells written by the create plus one changed cell of the update
		t.Fatalf("cell operations = %d, want 3", got)
	}
	if table := h.tableRow(tableID); table.Seq != 3 {
		t.Fatalf("table seq = %d, want 3", table.Seq)
	}
}

func TestUpdateNoOpDoesNotBumpVersion(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "same"}, tenant, user)

	res := h.patch("/v1/tables/"+tableID+"/records/"+record.str("id"),
		map[string]any{"data": map[string]any{title.ID: "same"}, "version": 1}, tenant, user)
	if res.status != http.StatusOK || res.number("version") != 1 {
		t.Fatalf("status=%d version=%d body %s", res.status, res.number("version"), res.raw)
	}
	if table := h.tableRow(tableID); table.Seq != 1 {
		t.Fatalf("table seq = %d, want 1 (no operation for a no-op update)", table.Seq)
	}
}

func TestUpdateNullClearsAndRequiredRejects(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	optional := h.addField(tenant, user, tableID, data.FieldInput{Name: "可空", Type: fieldtype.Text})
	required := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "必填", Type: fieldtype.Text, Required: true,
	})
	record := h.mustCreate(tableID, map[string]any{
		title.ID: "a", optional.ID: "value", required.ID: "keep",
	}, tenant, user)
	id := record.str("id")

	res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{optional.ID: nil}, "version": 1}, tenant, user)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	cellData := res.obj("data")
	if _, present := cellData[optional.ID]; present {
		t.Fatalf("cleared field is still present: %v", cellData[optional.ID])
	}
	if cellData[required.ID] != "keep" {
		t.Fatalf("untouched required field = %v", cellData[required.ID])
	}
	if _, present := h.recordData(id)[optional.ID]; present {
		t.Fatalf("database still holds the cleared field")
	}

	clear := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{required.ID: nil}, "version": 2}, tenant, user)
	if clear.status != http.StatusUnprocessableEntity || clear.code() != "validation.invalid" {
		t.Fatalf("status=%d code=%q body %s", clear.status, clear.code(), clear.raw)
	}
	if fields := diagFields(clear.details()); len(fields) != 1 || fields[0] != required.ID {
		t.Fatalf("details.fields = %v", fields)
	}
}

func TestUpdateRejectsSystemField(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	updatedTime := h.fieldByName(tenant, user, tableID, "更新时间")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)

	res := h.patch("/v1/tables/"+tableID+"/records/"+record.str("id"),
		map[string]any{"data": map[string]any{updatedTime.ID: "2025-01-01T00:00:00Z"}, "version": 1}, tenant, user)
	if res.status != http.StatusUnprocessableEntity || res.code() != "field.readonly" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
}

func TestTwoClientsSameVersionOnlyOneWins(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "base"}, tenant, user)
	id := record.str("id")

	first := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "one"}, "version": 1}, tenant, user)
	second := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "two"}, "version": 1}, tenant, user)
	if first.status != http.StatusOK {
		t.Fatalf("first status = %d body %s", first.status, first.raw)
	}
	if second.status != http.StatusConflict || second.code() != "record.version_conflict" {
		t.Fatalf("second status=%d code=%q body %s", second.status, second.code(), second.raw)
	}
	if got := h.recordData(id)[title.ID]; got != "one" {
		t.Fatalf("final value = %v, want one", got)
	}
}

func TestUpdateMissingRecordIsNotFound(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	res := h.patch("/v1/tables/"+tableID+"/records/does-not-exist",
		map[string]any{"data": map[string]any{title.ID: "x"}, "version": 1}, tenant, user)
	if res.status != http.StatusNotFound || res.code() != "resource.not_found" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
}

func TestCrossTenantRecordIsNotFound(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	other := h.tenant("other")
	user := h.user(tenant, "alice")
	intruder := h.user(other, "bob")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)

	res := h.patch("/v1/tables/"+tableID+"/records/"+record.str("id"),
		map[string]any{"data": map[string]any{title.ID: "b"}, "version": 1}, other, intruder)
	if res.status != http.StatusNotFound {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	if created := h.createRecord(tableID, map[string]any{title.ID: "c"}, other, intruder); created.status != http.StatusNotFound {
		t.Fatalf("cross-tenant create status = %d body %s", created.status, created.raw)
	}
}

func TestAuditFailureRollsBackWrite(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")

	h.failAudit(true)
	res := h.createRecord(tableID, map[string]any{title.ID: "a"}, tenant, user)
	if res.status != http.StatusInternalServerError {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	h.failAudit(false)
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("rolled-back write left %d records", got)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("rolled-back write left %d operations", got)
	}
	if table := h.tableRow(tableID); table.Seq != 0 || table.RecordCount != 0 {
		t.Fatalf("rolled-back write changed counters: seq=%d count=%d", table.Seq, table.RecordCount)
	}
}

func TestDeleteAndRestore(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)
	id := record.str("id")

	res := h.delete("/v1/tables/"+tableID+"/records/"+id, tenant, user)
	if res.status != http.StatusNoContent {
		t.Fatalf("delete status = %d body %s", res.status, res.raw)
	}
	if table := h.tableRow(tableID); table.RecordCount != 0 {
		t.Fatalf("record_count = %d, want 0", table.RecordCount)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1 AND kind='record_deleted'", tableID); got != 1 {
		t.Fatalf("delete operations = %d, want 1", got)
	}
	if got := h.countRows("SELECT count(*) FROM audit_logs WHERE action='record.delete'"); got != 1 {
		t.Fatalf("delete audit rows = %d, want 1", got)
	}
	if _, err := h.records.GetRecord(h.ctx(tenant, user), tableID, id); err == nil {
		t.Fatalf("deleted record is still readable")
	}
	// A repeated delete is idempotent and writes nothing new.
	again := h.delete("/v1/tables/"+tableID+"/records/"+id, tenant, user)
	if again.status != http.StatusNoContent {
		t.Fatalf("second delete status = %d body %s", again.status, again.raw)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1", tableID); got != 2 {
		t.Fatalf("operations after repeated delete = %d, want 2", got)
	}

	restored := h.post("/v1/tables/"+tableID+"/records/"+id+"/restore", nil, tenant, user)
	if restored.status != http.StatusOK {
		t.Fatalf("restore status = %d body %s", restored.status, restored.raw)
	}
	if restored.number("version") != 3 {
		t.Fatalf("restored version = %d, want 3 (continuous)", restored.number("version"))
	}
	if restored.obj("data")[title.ID] != "a" {
		t.Fatalf("restored data = %v", restored.obj("data"))
	}
	if table := h.tableRow(tableID); table.RecordCount != 1 {
		t.Fatalf("record_count after restore = %d, want 1", table.RecordCount)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1 AND kind='record_restored'", tableID); got != 1 {
		t.Fatalf("restore operations = %d, want 1", got)
	}
	if got := h.countRows("SELECT count(*) FROM audit_logs WHERE action='record.restore'"); got != 1 {
		t.Fatalf("restore audit rows = %d, want 1", got)
	}
	// Restoring an active record is idempotent.
	againRestore := h.post("/v1/tables/"+tableID+"/records/"+id+"/restore", nil, tenant, user)
	if againRestore.status != http.StatusOK || againRestore.number("version") != 3 {
		t.Fatalf("repeated restore status=%d version=%d", againRestore.status, againRestore.number("version"))
	}
}

func TestDeleteVersionGuardAndRestoreWindow(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)
	id := record.str("id")

	conflict := h.delete("/v1/tables/"+tableID+"/records/"+id+"?version=9", tenant, user)
	if conflict.status != http.StatusConflict || conflict.code() != "record.version_conflict" {
		t.Fatalf("status=%d code=%q body %s", conflict.status, conflict.code(), conflict.raw)
	}
	if res := h.delete("/v1/tables/"+tableID+"/records/"+id+"?version=1", tenant, user); res.status != http.StatusNoContent {
		t.Fatalf("versioned delete status = %d body %s", res.status, res.raw)
	}
	h.clock.Set(h.clock.Now().Add(31 * 24 * time.Hour))
	expired := h.post("/v1/tables/"+tableID+"/records/"+id+"/restore", nil, tenant, user)
	if expired.status != http.StatusNotFound || expired.code() != "resource.not_found" {
		t.Fatalf("status=%d code=%q body %s", expired.status, expired.code(), expired.raw)
	}
}
