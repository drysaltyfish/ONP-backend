package records_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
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
