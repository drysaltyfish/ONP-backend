package link_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
)

// titleRecord creates one record of tableID with the given primary value and
// returns its id.
func (h *harness) titleRecord(tableID, tenant, user, title string) string {
	h.t.Helper()
	primary := h.primaryField(tenant, user, tableID)
	record := h.mustCreate(tableID, tenant, user, map[string]any{primary.ID: title})
	id, _ := record["id"].(string)
	if id == "" {
		h.t.Fatalf("created record has no id: %v", record)
	}
	return id
}

// linkFixture builds the source table (with one link field) and a target table
// with one record, and returns their ids.
type linkFixture struct {
	tenant       string
	admin        string
	appID        string
	sourceTable  string
	targetTable  string
	linkField    string
	targetRecord string
	targetTitle  string
}

func newLinkFixture(t *testing.T) (*harness, linkFixture) {
	t.Helper()
	h := newHarness(t)
	tnt := h.tenant()
	tenant, admin := tnt.TenantID, tnt.UserID
	appID, sourceTable := h.newApp(tenant, admin, "orders")
	targetTable := h.createTable(tenant, admin, appID, "customers")
	ref := h.addLinkField(tenant, admin, sourceTable, "customer", targetTable)
	targetRecord := h.titleRecord(targetTable, tenant, admin, "Acme")
	return h, linkFixture{
		tenant: tenant, admin: admin, appID: appID, sourceTable: sourceTable,
		targetTable: targetTable, linkField: ref.ID, targetRecord: targetRecord,
		targetTitle: "Acme",
	}
}

func TestCreateRecordStoresTheLinkTargetID(t *testing.T) {
	h, f := newLinkFixture(t)

	res := h.createRecord(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})
	if res.status != http.StatusCreated {
		t.Fatalf("status = %d: %s", res.status, res.raw)
	}
	id, _ := res.body["id"].(string)
	if got := h.recordData(id)[f.linkField]; got != f.targetRecord {
		t.Fatalf("stored value = %v, want the plain id %q", got, f.targetRecord)
	}

	// The read shape {id} is accepted and normalized to the stored id.
	res = h.createRecord(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.linkField: map[string]any{"id": f.targetRecord, "label": "ignored"},
	})
	if res.status != http.StatusCreated {
		t.Fatalf("object shape status = %d: %s", res.status, res.raw)
	}
	id, _ = res.body["id"].(string)
	if got := h.recordData(id)[f.linkField]; got != f.targetRecord {
		t.Fatalf("stored value = %v, want %q", got, f.targetRecord)
	}

	// An explicit null clears the cell.
	if res := h.patch("/v1/tables/"+f.sourceTable+"/records/"+id, map[string]any{
		"data": map[string]any{f.linkField: nil}, "version": 1,
	}, f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("clear status = %d: %s", res.status, res.raw)
	}
	if _, present := h.recordData(id)[f.linkField]; present {
		t.Fatal("an explicit null must remove the stored key")
	}
}

func TestCreateRecordRejectsUnusableLinkTargets(t *testing.T) {
	h, f := newLinkFixture(t)
	otherAppID, otherAppTable := h.newApp(f.tenant, f.admin, "other")
	_ = otherAppID
	sameTenantOtherAppRecord := h.titleRecord(otherAppTable, f.tenant, f.admin, "Elsewhere")

	deletedRecord := h.titleRecord(f.targetTable, f.tenant, f.admin, "Gone")
	if res := h.delete("/v1/tables/"+f.targetTable+"/records/"+deletedRecord, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target record: %d %s", res.status, res.raw)
	}

	otherTnt := h.tenant()
	otherTenant, otherAdmin := otherTnt.TenantID, otherTnt.UserID
	_, otherTenantTable := h.newApp(otherTenant, otherAdmin, "orders")
	crossTenantRecord := h.titleRecord(otherTenantTable, otherTenant, otherAdmin, "Foreign")

	// "not visible" completes the matrix through a role with a row predicate.
	viewer := h.user(f.tenant, "viewer")
	targetTitle := h.primaryField(f.tenant, f.admin, f.targetTable)
	h.scopedRole(f.tenant, f.admin, f.appID, f.targetTable, viewer,
		map[string][]string{"record": {"read"}},
		map[string]any{"field": targetTitle.ID, "op": "eq", "value": "Acme"}, nil)
	h.scopedRole(f.tenant, f.admin, f.appID, f.sourceTable, viewer,
		map[string][]string{"record": {"create", "read"}}, nil, nil)
	h.titleRecord(f.targetTable, f.tenant, f.admin, "Hidden")
	hiddenPrimary := h.primaryField(f.tenant, f.admin, f.targetTable)
	var hiddenRecord string
	for _, item := range h.listRecords(f.targetTable, f.tenant, f.admin).items() {
		record, _ := item.(map[string]any)
		if dataOf(record)[hiddenPrimary.ID] == "Hidden" {
			hiddenRecord, _ = record["id"].(string)
		}
	}
	if hiddenRecord == "" {
		t.Fatal("could not locate the hidden target record")
	}

	// A user without any read permission on the target table.
	stranger := h.user(f.tenant, "stranger")
	h.scopedRole(f.tenant, f.admin, f.appID, f.sourceTable, stranger,
		map[string][]string{"record": {"create", "read"}}, nil, nil)

	deletedTableTenant := f.tenant
	deletedTableID := h.createTable(deletedTableTenant, f.admin, f.appID, "legacy")
	deletedTableRecord := h.titleRecord(deletedTableID, f.tenant, f.admin, "Legacy")
	legacyRef := h.addLinkField(f.tenant, f.admin, f.sourceTable, "legacy", deletedTableID)
	if res := h.delete("/v1/tables/"+deletedTableID, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target table: %d %s", res.status, res.raw)
	}

	cases := []struct {
		name   string
		field  string
		value  any
		tenant string
		user   string
	}{
		{"missing record", f.linkField, testIDs.New(), f.tenant, f.admin},
		{"malformed id", f.linkField, "not-a-record-id", f.tenant, f.admin},
		{"deleted record", f.linkField, deletedRecord, f.tenant, f.admin},
		{"other app record", f.linkField, sameTenantOtherAppRecord, f.tenant, f.admin},
		{"cross tenant record", f.linkField, crossTenantRecord, f.tenant, f.admin},
		{"deleted target table", legacyRef.ID, deletedTableRecord, f.tenant, f.admin},
		{"outside the row predicate", f.linkField, hiddenRecord, f.tenant, viewer},
		{"unreadable target table", f.linkField, f.targetRecord, f.tenant, stranger},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			res := h.createRecord(f.sourceTable, testCase.tenant, testCase.user, map[string]any{
				testCase.field: testCase.value,
			})
			if res.status != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422: %s", res.status, res.raw)
			}
			if code := res.code(); code != "validation.link_target_invalid" {
				t.Fatalf("code = %q: %s", code, res.raw)
			}
			if got, _ := res.details()["field"].(string); got != testCase.field {
				t.Fatalf("details.field = %q, want %q: %s", got, testCase.field, res.raw)
			}
		})
	}

	// Nothing was written: the rejected records never landed.
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", f.sourceTable); got != 0 {
		t.Fatalf("source table holds %d records, want 0", got)
	}
}

func TestUpdateRevalidatesOnlyChangedLinkValues(t *testing.T) {
	h, f := newLinkFixture(t)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetRecord})
	recordID, _ := created["id"].(string)
	version := int64(created["version"].(float64))

	// Delete the target: the reference becomes dangling but stays readable.
	if res := h.delete("/v1/tables/"+f.targetTable+"/records/"+f.targetRecord, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target record: %d %s", res.status, res.raw)
	}

	// Echoing the unchanged (dangling) value back is not a new write.
	res := h.patch("/v1/tables/"+f.sourceTable+"/records/"+recordID, map[string]any{
		"data": map[string]any{f.linkField: f.targetRecord}, "version": version,
	}, f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("echoing a dangling value = %d %s", res.status, res.raw)
	}

	// Changing it to an unusable target is rejected.
	res = h.patch("/v1/tables/"+f.sourceTable+"/records/"+recordID, map[string]any{
		"data": map[string]any{f.linkField: testIDs.New()}, "version": version,
	}, f.tenant, f.admin)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.link_target_invalid" {
		t.Fatalf("invalid retarget = %d %s", res.status, res.raw)
	}
}

func TestBatchCreateRollsBackOnAnInvalidLink(t *testing.T) {
	h, f := newLinkFixture(t)
	// The batch limit is 1000; the invalid item sits inside a full batch so the
	// rollback and the reported index are proven at the documented size.
	const total = 1000
	const badIndex = 731
	items := make([]map[string]any, 0, total)
	for index := 0; index < total; index++ {
		value := f.targetRecord
		if index == badIndex {
			value = testIDs.New()
		}
		items = append(items, map[string]any{"data": map[string]any{f.linkField: value}})
	}
	res := h.post("/v1/tables/"+f.sourceTable+"/records:batchCreate", map[string]any{"records": items}, f.tenant, f.admin)
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d: %s", res.status, res.raw)
	}
	if code := res.code(); code != "validation.link_target_invalid" {
		t.Fatalf("code = %q: %s", code, res.raw)
	}
	index, _ := res.details()["index"].(float64)
	if int(index) != badIndex {
		t.Fatalf("details.index = %v, want %d: %s", res.details()["index"], badIndex, res.raw)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", f.sourceTable); got != 0 {
		t.Fatalf("the batch left %d records, want 0", got)
	}
}

func TestDryRunReportsAnInvalidLink(t *testing.T) {
	h, f := newLinkFixture(t)
	res := h.post("/v1/tables/"+f.sourceTable+"/records:validate", map[string]any{
		"data": map[string]any{f.linkField: testIDs.New()},
	}, f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("status = %d: %s", res.status, res.raw)
	}
	if valid, _ := res.body["valid"].(bool); valid {
		t.Fatalf("dry run reported a valid record: %s", res.raw)
	}
	errors, _ := res.body["errors"].([]any)
	if len(errors) == 0 {
		t.Fatalf("dry run reported no errors: %s", res.raw)
	}
	entry, _ := errors[0].(map[string]any)
	if entry["code"] != "validation.link_target_invalid" {
		t.Fatalf("error code = %v: %s", entry["code"], res.raw)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", f.sourceTable); got != 0 {
		t.Fatalf("the dry run wrote %d records", got)
	}
}

func TestLinkFieldDeclaresTheDocumentedOperators(t *testing.T) {
	registry := fieldtype.Default()
	for _, op := range []string{"eq", "neq", "is_empty", "is_not_empty"} {
		if !registry.SupportsOperator(fieldtype.Link, op) {
			t.Fatalf("link must support %s", op)
		}
	}
	if registry.SupportsOperator(fieldtype.Link, "gt") {
		t.Fatal("link must not support ordering operators")
	}
	if registry.Comparable(fieldtype.Link) {
		t.Fatal("link must not be comparable")
	}
	label := registry.Label(fieldtype.Link)
	if label != link.TypeLabel {
		t.Fatalf("label = %q, want %q", label, link.TypeLabel)
	}
	_ = fmt.Sprint(label)
}
