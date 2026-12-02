package records_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

func TestValidateDryRunHasNoSideEffects(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")

	res := h.post("/v1/tables/"+tableID+"/records:validate",
		map[string]any{"data": map[string]any{title.ID: "hello"}}, tenant, user)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	if res.body["valid"] != true {
		t.Fatalf("valid = %v body %s", res.body["valid"], res.raw)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("dry run created %d records", got)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("dry run wrote %d operations", got)
	}
	if got := h.countRows("SELECT count(*) FROM audit_logs WHERE action LIKE 'record.%'"); got != 0 {
		t.Fatalf("dry run wrote %d record audit rows", got)
	}
	if table := h.tableRow(tableID); table.Seq != 0 || table.RecordCount != 0 {
		t.Fatalf("dry run changed counters: seq=%d count=%d", table.Seq, table.RecordCount)
	}
}

func TestValidateReportsTheSameErrorsAsTheWrite(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	required := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "必填", Type: fieldtype.Text, Required: true,
	})
	number := h.addField(tenant, user, tableID, data.FieldInput{Name: "数字", Type: fieldtype.Number})
	unique := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "唯一", Type: fieldtype.Text, Unique: true,
	})
	h.mustCreate(tableID, map[string]any{title.ID: "taken", required.ID: "x", unique.ID: "dup"}, tenant, user)

	invalid := h.post("/v1/tables/"+tableID+"/records:validate",
		map[string]any{"data": map[string]any{title.ID: "x", number.ID: "abc"}}, tenant, user)
	if invalid.status != http.StatusOK || invalid.body["valid"] != false {
		t.Fatalf("status=%d body %s", invalid.status, invalid.raw)
	}
	errorsList, _ := invalid.body["errors"].([]any)
	if len(errorsList) == 0 {
		t.Fatalf("errors = %v", invalid.body["errors"])
	}
	// The real write fails with the same code.
	write := h.createRecord(tableID, map[string]any{title.ID: "x", number.ID: "abc"}, tenant, user)
	if write.status != http.StatusUnprocessableEntity {
		t.Fatalf("write status = %d body %s", write.status, write.raw)
	}

	duplicate := h.post("/v1/tables/"+tableID+"/records:validate",
		map[string]any{"data": map[string]any{title.ID: "y", required.ID: "y", unique.ID: "dup"}}, tenant, user)
	if duplicate.status != http.StatusOK || duplicate.body["valid"] != false {
		t.Fatalf("duplicate status=%d body %s", duplicate.status, duplicate.raw)
	}
	dupErrors, _ := duplicate.body["errors"].([]any)
	found := false
	for _, raw := range dupErrors {
		entry, _ := raw.(map[string]any)
		if entry["code"] == "validation.duplicate_value" {
			found = true
		}
	}
	if !found {
		t.Fatalf("duplicate error missing: %v", duplicate.body["errors"])
	}
	// The dry run never reserves the unique value.
	if res := h.createRecord(tableID, map[string]any{title.ID: "z", required.ID: "z", unique.ID: "fresh"}, tenant, user); res.status != http.StatusCreated {
		t.Fatalf("create status = %d body %s", res.status, res.raw)
	}
}

// dryRunErrorCode reads the error code the dry run reports in its 200 body.
func dryRunErrorCode(res apiResponse) string {
	entries, _ := res.body["errors"].([]any)
	if len(entries) == 0 {
		return ""
	}
	entry, _ := entries[0].(map[string]any)
	code, _ := entry["code"].(string)
	return code
}

// TestValidateDryRunMatchesTheRealWrite pins records:validate to the one write
// pipeline: it is a ModePreview wrapper, so it answers the same decision as the
// real write on the same input, including limit.record_count, which the
// hand-written second pipeline never checked.
func TestValidateDryRunMatchesTheRealWrite(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	number := h.addField(tenant, owner, tableID, data.FieldInput{Name: "数字", Type: fieldtype.Number})
	unique := h.addField(tenant, owner, tableID, data.FieldInput{Name: "唯一", Type: fieldtype.Text, Unique: true})
	h.mustCreate(tableID, map[string]any{title.ID: "taken", unique.ID: "dup"}, tenant, owner)

	// The dry run and the real write answer every validation decision the same
	// way: a row the write accepts is valid, a rejected row reports the write's
	// own code.
	for _, row := range []map[string]any{
		{title.ID: "second"},
		{title.ID: "x", number.ID: "abc"},
		{title.ID: "y", unique.ID: "dup"},
	} {
		dry := h.post("/v1/tables/"+tableID+"/records:validate", map[string]any{"data": row}, tenant, owner)
		write := h.createRecord(tableID, row, tenant, owner)
		if write.status == http.StatusCreated {
			if dry.status != http.StatusOK || dry.body["valid"] != true {
				t.Fatalf("dry run refused a row the write accepted: status=%d body %s (write %s)",
					dry.status, dry.raw, write.raw)
			}
			continue
		}
		if dry.status != http.StatusOK || dry.body["valid"] != false {
			t.Fatalf("dry run status=%d body %s, want 200 valid=false (write %s)", dry.status, dry.raw, write.raw)
		}
		if got, want := dryRunErrorCode(dry), write.code(); got != want {
			t.Fatalf("dry run code = %q, write code = %q", got, want)
		}
	}

	// limit.record_count is a resource limit, not a field decision: the dry run
	// answers the write's own typed limit rejection (409 limit.record_count_exceeded,
	// configsvc.KindRecords) instead of a 200 valid body.
	actor := configsvc.Actor{UserID: owner, TenantID: tenant, Scopes: []string{"tenant_admin"}}
	ctx := reqctx.WithTenantID(context.Background(), tenant)
	if _, err := h.config.SetTenantLimits(ctx, actor, tenant, map[string]int{configsvc.KeyRecordCount: 1}); err != nil {
		t.Fatalf("set the record limit: %v", err)
	}
	row := map[string]any{title.ID: "third"}
	dry := h.post("/v1/tables/"+tableID+"/records:validate", map[string]any{"data": row}, tenant, owner)
	write := h.createRecord(tableID, row, tenant, owner)
	if write.status == http.StatusCreated || write.code() != "limit.record_count_exceeded" {
		t.Fatalf("real write = %d %q, want the record-count limit rejection: %s", write.status, write.code(), write.raw)
	}
	if dry.status != write.status || dry.code() != write.code() {
		t.Fatalf("dry run = %d %q, want the write's %d %q: %s",
			dry.status, dry.code(), write.status, write.code(), dry.raw)
	}
}
func TestValidateRejectsSystemField(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	createdBy := h.fieldByName(tenant, user, tableID, "创建人")
	res := h.post("/v1/tables/"+tableID+"/records:validate",
		map[string]any{"data": map[string]any{createdBy.ID: "someone"}}, tenant, user)
	if res.status != http.StatusOK || res.body["valid"] != false {
		t.Fatalf("status=%d body %s", res.status, res.raw)
	}
	errorsList, _ := res.body["errors"].([]any)
	if len(errorsList) != 1 {
		t.Fatalf("errors = %v", res.body["errors"])
	}
	entry, _ := errorsList[0].(map[string]any)
	if entry["code"] != "field.readonly" {
		t.Fatalf("code = %v", entry["code"])
	}
}

// TestValidateAlwaysReportsTheWarningsMember pins the shape of the dry-run
// answer: warnings is always present, and a table without relation fields is
// one the dry run can answer completely, so it reports none. The relation gap
// itself is covered by the duplex and link fixtures in internal/link.
func TestValidateAlwaysReportsTheWarningsMember(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")

	res := h.post("/v1/tables/"+tableID+"/records:validate",
		map[string]any{"data": map[string]any{title.ID: "hello"}}, tenant, user)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	raw, present := res.body["warnings"]
	if !present {
		t.Fatalf("the response has no warnings member: %s", res.raw)
	}
	warnings, ok := raw.([]any)
	if !ok {
		t.Fatalf("warnings = %T, want an array: %s", raw, res.raw)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v, want none for a table without relation fields", warnings)
	}
}
