package link_test

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
)

// lookupFixture builds the two tables a lookup needs: the source table with a
// single-value link and a bidirectional relation to the same target table, and
// the target table with a primary title and one number field.
type lookupFixture struct {
	tenant      string
	admin       string
	appID       string
	sourceTable string
	targetTable string
	linkField   string
	duplexField string
	titleField  string
	amountField string
	targetID    string
	targetTitle string
}

func newLookupFixture(t *testing.T) (*harness, lookupFixture) {
	t.Helper()
	h := newHarness(t)
	tnt := h.tenant()
	tenant, admin := tnt.TenantID, tnt.UserID
	appID, sourceTable := h.newApp(tenant, admin, "orders")
	targetTable := h.createTable(tenant, admin, appID, "customers")
	title := h.primaryField(tenant, admin, targetTable)
	amount := h.addField(tenant, admin, targetTable, data.FieldInput{
		Name: "amount", Type: fieldtype.Number, Property: map[string]any{"precision": 2},
	})
	ref := h.addLinkField(tenant, admin, sourceTable, "customer", targetTable)
	duplex := h.addField(tenant, admin, sourceTable, data.FieldInput{
		Name: "deals", Type: fieldtype.DuplexLink,
		Property: map[string]any{link.PropertyTargetTableID: targetTable},
	})
	target := h.mustCreate(targetTable, tenant, admin, map[string]any{title.ID: "Acme", amount.ID: "10"})
	return h, lookupFixture{
		tenant: tenant, admin: admin, appID: appID, sourceTable: sourceTable,
		targetTable: targetTable, linkField: ref.ID, duplexField: duplex.ID,
		titleField: title.ID, amountField: amount.ID,
		targetID: target["id"].(string), targetTitle: "Acme",
	}
}

// addLookupField creates the lookup definition a test starts from.
func (h *harness) addLookupField(f lookupFixture, name, linkFieldID, targetFieldID string) data.Field {
	h.t.Helper()
	return h.addField(f.tenant, f.admin, f.sourceTable, data.FieldInput{
		Name: name, Type: fieldtype.Lookup,
		Property: map[string]any{
			link.PropertyLinkFieldID:   linkFieldID,
			link.PropertyTargetFieldID: targetFieldID,
		},
	})
}

// lookupFieldInput is the create body of one lookup field.
func lookupFieldInput(name, linkFieldID, targetFieldID string) map[string]any {
	return map[string]any{
		"name": name, "type": string(fieldtype.Lookup),
		"property": map[string]any{
			link.PropertyLinkFieldID:   linkFieldID,
			link.PropertyTargetFieldID: targetFieldID,
		},
	}
}

func TestLookupFieldDefinitionIsAccepted(t *testing.T) {
	h, f := newLookupFixture(t)
	res := h.post("/v1/tables/"+f.sourceTable+"/fields",
		lookupFieldInput("customer name", f.linkField, f.titleField), f.tenant, f.admin)
	if res.status != http.StatusCreated {
		t.Fatalf("create lookup: %d %s", res.status, res.raw)
	}
	if res.body["type"] != string(fieldtype.Lookup) {
		t.Fatalf("type = %v, want lookup: %s", res.body["type"], res.raw)
	}
	property, _ := res.body["property"].(map[string]any)
	if property[link.PropertyLinkFieldID] != f.linkField || property[link.PropertyTargetFieldID] != f.titleField {
		t.Fatalf("property = %v", property)
	}
	// The definition is stored, so it comes back from the list too.
	stored := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "customer name")
	if stored.Type != fieldtype.Lookup || stored.Property[link.PropertyTargetFieldID] != f.titleField {
		t.Fatalf("stored = %+v", stored)
	}
}

func TestLookupDefinitionRejectsANonRelationLinkField(t *testing.T) {
	h, f := newLookupFixture(t)
	primary := h.primaryField(f.tenant, f.admin, f.sourceTable)
	res := h.post("/v1/tables/"+f.sourceTable+"/fields",
		lookupFieldInput("bad link", primary.ID, f.titleField), f.tenant, f.admin)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("status/code = %d %q: %s", res.status, res.code(), res.raw)
	}
	if got := attributeOf(t, res); got != "property."+link.PropertyLinkFieldID {
		t.Fatalf("attribute = %q, want property.link_field_id", got)
	}
}

func TestLookupDefinitionRejectsAChainedLookup(t *testing.T) {
	h, f := newLookupFixture(t)
	first := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	res := h.post("/v1/tables/"+f.sourceTable+"/fields",
		lookupFieldInput("chained", first.ID, f.titleField), f.tenant, f.admin)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.link_depth_exceeded" {
		t.Fatalf("status/code = %d %q: %s", res.status, res.code(), res.raw)
	}
}

func TestLookupDefinitionRejectsAForeignTargetField(t *testing.T) {
	h, f := newLookupFixture(t)
	foreign := h.primaryField(f.tenant, f.admin, f.sourceTable)
	res := h.post("/v1/tables/"+f.sourceTable+"/fields",
		lookupFieldInput("bad target", f.linkField, foreign.ID), f.tenant, f.admin)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("status/code = %d %q: %s", res.status, res.code(), res.raw)
	}
	if got := attributeOf(t, res); got != "property."+link.PropertyTargetFieldID {
		t.Fatalf("attribute = %q, want property.target_field_id", got)
	}
}

func TestLookupDefinitionRejectsADanglingTargetField(t *testing.T) {
	h, f := newLookupFixture(t)
	extra := h.addField(f.tenant, f.admin, f.targetTable, data.FieldInput{Name: "extra", Type: fieldtype.Text})
	if res := h.delete("/v1/tables/"+f.targetTable+"/fields/"+extra.ID, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target field: %d %s", res.status, res.raw)
	}
	res := h.post("/v1/tables/"+f.sourceTable+"/fields",
		lookupFieldInput("gone", f.linkField, extra.ID), f.tenant, f.admin)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("status/code = %d %q: %s", res.status, res.code(), res.raw)
	}
	if got := attributeOf(t, res); got != "property."+link.PropertyTargetFieldID {
		t.Fatalf("attribute = %q", got)
	}
}

func TestLookupDefinitionRejectsUnknownAttributes(t *testing.T) {
	h, f := newLookupFixture(t)
	body := lookupFieldInput("bad attr", f.linkField, f.titleField)
	body["property"].(map[string]any)["rollup"] = "count"
	res := h.post("/v1/tables/"+f.sourceTable+"/fields", body, f.tenant, f.admin)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("status/code = %d %q: %s", res.status, res.code(), res.raw)
	}
}

func TestLookupFieldCannotBeUnique(t *testing.T) {
	h, f := newLookupFixture(t)
	body := lookupFieldInput("unique lookup", f.linkField, f.titleField)
	body["unique"] = true
	res := h.post("/v1/tables/"+f.sourceTable+"/fields", body, f.tenant, f.admin)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("status/code = %d %q: %s", res.status, res.code(), res.raw)
	}
}

func TestLookupFieldCannotBeRequired(t *testing.T) {
	h, f := newLookupFixture(t)
	body := lookupFieldInput("required lookup", f.linkField, f.titleField)
	body["required"] = true
	res := h.post("/v1/tables/"+f.sourceTable+"/fields", body, f.tenant, f.admin)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("status/code = %d %q: %s", res.status, res.code(), res.raw)
	}
}

func TestLookupCellIsReadOnly(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	res := h.createRecord(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.linkField: f.targetID, lookup.ID: "forged",
	})
	if res.status != http.StatusUnprocessableEntity || res.code() != "field.readonly" {
		t.Fatalf("status/code = %d %q: %s", res.status, res.code(), res.raw)
	}
}

// lookupOf returns the single-value lookup object of one record payload.
func (h *harness) lookupOf(res apiResponse, fieldID string) map[string]any {
	h.t.Helper()
	value, present := dataOf(res.body)[fieldID]
	if !present {
		h.t.Fatalf("lookup field %s is absent: %s", fieldID, res.raw)
	}
	object, ok := value.(map[string]any)
	if !ok {
		h.t.Fatalf("lookup field %s is not an object: %s", fieldID, res.raw)
	}
	return object
}

func TestLookupReturnsTheTargetFieldValue(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetID})
	recordID, _ := created["id"].(string)

	res := h.getRecord(f.sourceTable, recordID, f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("get record: %d %s", res.status, res.raw)
	}
	value := h.lookupOf(res, lookup.ID)
	if value["id"] != f.targetID {
		t.Fatalf("id = %v, want %q", value["id"], f.targetID)
	}
	if value["value"] != f.targetTitle {
		t.Fatalf("value = %v, want %q", value["value"], f.targetTitle)
	}
	if dangling, _ := value["dangling"].(bool); dangling {
		t.Fatalf("a live target must not be dangling: %s", res.raw)
	}

	// The list path renders the same shape.
	list := h.listRecords(f.sourceTable, f.tenant, f.admin)
	listed := h.lookupOf(apiResponse{body: list.item(0), raw: list.raw}, lookup.ID)
	if listed["value"] != f.targetTitle {
		t.Fatalf("list lookup = %v", listed)
	}
}

func TestLookupReturnsANumberTargetValue(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer amount", f.linkField, f.amountField)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetID})
	recordID, _ := created["id"].(string)

	value := h.lookupOf(h.getRecord(f.sourceTable, recordID, f.tenant, f.admin), lookup.ID)
	if value["value"] != "10" {
		t.Fatalf("value = %v, want the stored decimal string %q", value["value"], "10")
	}
}

func TestLookupReturnsAnArrayForAMultiValueRelation(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "deal names", f.duplexField, f.titleField)
	title := h.primaryField(f.tenant, f.admin, f.targetTable)
	second := h.mustCreate(f.targetTable, f.tenant, f.admin, map[string]any{title.ID: "Globex"})["id"].(string)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []string{second, f.targetID},
	})
	recordID, _ := created["id"].(string)

	res := h.getRecord(f.sourceTable, recordID, f.tenant, f.admin)
	values, ok := dataOf(res.body)[lookup.ID].([]any)
	if !ok || len(values) != 2 {
		t.Fatalf("multi-value lookup = %v: %s", dataOf(res.body)[lookup.ID], res.raw)
	}
	// The stored set is ordered by target id, so the array is stable.
	first, _ := values[0].(map[string]any)
	if first["id"] == nil {
		t.Fatalf("member = %v", first)
	}
	seen := map[string]any{}
	for _, item := range values {
		member, _ := item.(map[string]any)
		id, _ := member["id"].(string)
		seen[id] = member["value"]
	}
	if seen[f.targetID] != f.targetTitle || seen[second] != "Globex" {
		t.Fatalf("members = %v", seen)
	}

	// A second read renders the same order.
	again := h.getRecord(f.sourceTable, recordID, f.tenant, f.admin)
	repeated, _ := dataOf(again.body)[lookup.ID].([]any)
	for index := range values {
		left, _ := values[index].(map[string]any)
		right, _ := repeated[index].(map[string]any)
		if left["id"] != right["id"] {
			t.Fatalf("member %d moved: %v vs %v", index, left, right)
		}
	}
}

func TestLookupIsNullForAnEmptyRelation(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{})
	recordID, _ := created["id"].(string)

	res := h.getRecord(f.sourceTable, recordID, f.tenant, f.admin)
	if value, present := dataOf(res.body)[lookup.ID]; !present || value != nil {
		t.Fatalf("an empty relation must render null, got %v: %s", value, res.raw)
	}
}

func TestLookupValueIsNullWhenTheTargetTableIsNotReadable(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetID})
	recordID, _ := created["id"].(string)
	reader := h.user(f.tenant, "reader")
	h.scopedRole(f.tenant, f.admin, f.appID, f.sourceTable, reader,
		map[string][]string{"record": {"read"}}, nil, nil)

	res := h.getRecord(f.sourceTable, recordID, f.tenant, reader)
	if res.status != http.StatusOK {
		t.Fatalf("get record: %d %s", res.status, res.raw)
	}
	value := h.lookupOf(res, lookup.ID)
	if value["value"] != nil {
		t.Fatalf("an unreadable target table must render null, got %v", value["value"])
	}
	if dangling, _ := value["dangling"].(bool); dangling {
		t.Fatalf("an unreadable target must not be reported as dangling: %v", value)
	}
}

func TestLookupValueIsNullWhenTheTargetFieldIsNotReadable(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetID})
	recordID, _ := created["id"].(string)
	reader := h.user(f.tenant, "reader")
	h.scopedRole(f.tenant, f.admin, f.appID, f.sourceTable, reader,
		map[string][]string{"record": {"read"}}, nil, nil)
	h.scopedRole(f.tenant, f.admin, f.appID, f.targetTable, reader,
		map[string][]string{"record": {"read"}}, nil,
		map[string]any{f.titleField: map[string]any{"read": false}})

	res := h.getRecord(f.sourceTable, recordID, f.tenant, reader)
	if res.status != http.StatusOK {
		t.Fatalf("get record: %d %s", res.status, res.raw)
	}
	value := h.lookupOf(res, lookup.ID)
	if value["value"] != nil {
		t.Fatalf("an unreadable target field must render null, got %v", value["value"])
	}
	if value["id"] != f.targetID {
		t.Fatalf("the reference must survive: %v", value)
	}
}

func TestLookupIsDanglingAfterTheTargetRecordIsDeleted(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetID})
	recordID, _ := created["id"].(string)

	if res := h.delete("/v1/tables/"+f.targetTable+"/records/"+f.targetID, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target record: %d %s", res.status, res.raw)
	}
	value := h.lookupOf(h.getRecord(f.sourceTable, recordID, f.tenant, f.admin), lookup.ID)
	if dangling, _ := value["dangling"].(bool); !dangling {
		t.Fatalf("a deleted target must be dangling: %v", value)
	}
	if value["id"] != f.targetID {
		t.Fatalf("the reference must be preserved: %v", value)
	}
	if value["value"] != nil {
		t.Fatalf("a deleted target has no value to read: %v", value)
	}
}

func TestLookupIsDanglingAfterTheTargetTableIsDeleted(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetID})
	recordID, _ := created["id"].(string)

	if res := h.delete("/v1/tables/"+f.targetTable, f.tenant, f.admin); res.status != http.StatusNoContent {
		t.Fatalf("delete target table: %d %s", res.status, res.raw)
	}
	value := h.lookupOf(h.getRecord(f.sourceTable, recordID, f.tenant, f.admin), lookup.ID)
	if dangling, _ := value["dangling"].(bool); !dangling || value["value"] != nil {
		t.Fatalf("a deleted target table must be dangling and unavailable: %v", value)
	}
}

func TestLookupCostDoesNotGrowWithPageSize(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	const total = 100
	h.seedLinkedRecords(linkFixture{
		tenant: f.tenant, admin: f.admin, sourceTable: f.sourceTable,
		linkField: f.linkField, targetRecord: f.targetID,
	}, total)

	h.counter.reset()
	res := h.get("/v1/tables/"+f.sourceTable+"/records?limit="+strconv.Itoa(total), f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("list: %d %s", res.status, res.raw)
	}
	if len(res.items()) != total {
		t.Fatalf("page holds %d records", len(res.items()))
	}
	full := len(h.counter.statements())
	for _, item := range res.items() {
		record, _ := item.(map[string]any)
		value, _ := dataOf(record)[lookup.ID].(map[string]any)
		if value["value"] != f.targetTitle {
			t.Fatalf("lookup of a seeded record = %v", value)
		}
	}

	h.counter.reset()
	if res := h.get("/v1/tables/"+f.sourceTable+"/records?limit=1", f.tenant, f.admin); res.status != http.StatusOK {
		t.Fatalf("single page: %d %s", res.status, res.raw)
	}
	single := len(h.counter.statements())
	if single != full {
		t.Fatalf("statement count grew with the page: %d for one record, %d for %d", single, full, total)
	}
	// The lookup shares the link summary load: one tables+apps query and one
	// records query for the whole page.
	if full > 2 {
		t.Fatalf("the lookup issued %d statements for one target table: %v", full, h.counter.statements())
	}
}

func TestFilterByLookupValueMatchesTheRightRecords(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	title := h.primaryField(f.tenant, f.admin, f.targetTable)
	other := h.mustCreate(f.targetTable, f.tenant, f.admin, map[string]any{title.ID: "Globex"})["id"].(string)
	acme := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetID})["id"].(string)
	h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: other})
	h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{})

	res := h.queryRecords(f.sourceTable, f.tenant, f.admin, map[string]any{
		"filter": map[string]any{"field": lookup.ID, "op": "eq", "value": f.targetTitle},
	})
	if res.status != http.StatusOK {
		t.Fatalf("query: %d %s", res.status, res.raw)
	}
	if len(res.items()) != 1 {
		t.Fatalf("matched %d records, want 1: %s", len(res.items()), res.raw)
	}
	if res.item(0)["id"] != acme {
		t.Fatalf("matched %v, want the Acme record", res.item(0)["id"])
	}

	// is_empty covers both "no relation" and "target field empty".
	empty := h.queryRecords(f.sourceTable, f.tenant, f.admin, map[string]any{
		"filter": map[string]any{"field": lookup.ID, "op": "is_empty"},
	})
	if empty.status != http.StatusOK || len(empty.items()) != 1 {
		t.Fatalf("is_empty matched %d records: %s", len(empty.items()), empty.raw)
	}
}

func TestLookupFilterMatchesAMultiValueRelation(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "deal names", f.duplexField, f.titleField)
	title := h.primaryField(f.tenant, f.admin, f.targetTable)
	other := h.mustCreate(f.targetTable, f.tenant, f.admin, map[string]any{title.ID: "Globex"})["id"].(string)
	both := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []string{f.targetID, other},
	})["id"].(string)
	h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.duplexField: []string{other}})

	res := h.queryRecords(f.sourceTable, f.tenant, f.admin, map[string]any{
		"filter": map[string]any{"field": lookup.ID, "op": "eq", "value": f.targetTitle},
	})
	if res.status != http.StatusOK || len(res.items()) != 1 {
		t.Fatalf("multi-value lookup filter: %d %d items: %s", res.status, len(res.items()), res.raw)
	}
	if res.item(0)["id"] != both {
		t.Fatalf("matched %v, want the record holding both targets", res.item(0)["id"])
	}
}

func TestLookupFilterRespectsTheTargetRowPredicate(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{f.linkField: f.targetID})
	reader := h.user(f.tenant, "reader")
	h.scopedRole(f.tenant, f.admin, f.appID, f.sourceTable, reader,
		map[string][]string{"record": {"read"}}, nil, nil)
	// The caller may read the target table, but not the target row.
	h.scopedRole(f.tenant, f.admin, f.appID, f.targetTable, reader,
		map[string][]string{"record": {"read"}},
		map[string]any{"field": f.titleField, "op": "neq", "value": f.targetTitle}, nil)

	res := h.queryRecords(f.sourceTable, f.tenant, reader, map[string]any{
		"filter": map[string]any{"field": lookup.ID, "op": "eq", "value": f.targetTitle},
	})
	if res.status != http.StatusOK {
		t.Fatalf("query: %d %s", res.status, res.raw)
	}
	if len(res.items()) != 0 {
		t.Fatalf("a target row outside the predicate must not match: %s", res.raw)
	}

	empty := h.queryRecords(f.sourceTable, f.tenant, reader, map[string]any{
		"filter": map[string]any{"field": lookup.ID, "op": "is_empty"},
	})
	if empty.status != http.StatusOK || len(empty.items()) != 1 {
		t.Fatalf("an invisible target row leaves the lookup empty: %d %d items: %s",
			empty.status, len(empty.items()), empty.raw)
	}
}

func TestSortingByLookupIsRejected(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	res := h.queryRecords(f.sourceTable, f.tenant, f.admin, map[string]any{
		"sort": []map[string]any{{"field": lookup.ID, "direction": "asc"}},
	})
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.sort_not_supported" {
		t.Fatalf("status/code = %d %q: %s", res.status, res.code(), res.raw)
	}
	if field, _ := res.details()["field"].(string); field != lookup.ID {
		t.Fatalf("details.field = %v, want %q", res.details()["field"], lookup.ID)
	}
}

func TestAggregatingALookupIsRejected(t *testing.T) {
	h, f := newLookupFixture(t)
	lookup := h.addLookupField(f, "customer name", f.linkField, f.titleField)
	group := h.post("/v1/tables/"+f.sourceTable+"/records:aggregate", map[string]any{
		"group_by": []string{lookup.ID},
		"metrics":  []map[string]any{{"fn": "count"}},
	}, f.tenant, f.admin)
	if group.status != http.StatusUnprocessableEntity || group.code() != "validation.aggregate_not_supported" {
		t.Fatalf("group_by status/code = %d %q: %s", group.status, group.code(), group.raw)
	}
	metric := h.post("/v1/tables/"+f.sourceTable+"/records:aggregate", map[string]any{
		"metrics": []map[string]any{{"field": lookup.ID, "fn": "count"}},
	}, f.tenant, f.admin)
	if metric.status != http.StatusUnprocessableEntity || metric.code() != "validation.aggregate_not_supported" {
		t.Fatalf("metric status/code = %d %q: %s", metric.status, metric.code(), metric.raw)
	}
}
