package link_test

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/link"
)

// duplexFixture builds a source table with one duplex relation field pointing at
// a target table with two records.
type duplexFixture struct {
	tenant      string
	admin       string
	appID       string
	sourceTable string
	targetTable string
	duplexField string
	targetA     string
	targetB     string
}

func newDuplexFixture(t *testing.T) (*harness, duplexFixture) {
	t.Helper()
	return newDuplexFixtureOn(t, newHarness(t))
}

// newDuplexFixtureOn builds the fixture on an existing harness, so a test can
// choose the construction options of the stack.
func newDuplexFixtureOn(t *testing.T, h *harness) (*harness, duplexFixture) {
	t.Helper()
	tnt := h.tenant()
	tenant, admin := tnt.TenantID, tnt.UserID
	appID, _ := h.newApp(tenant, admin, "duplex-app")
	sourceTable := h.createTable(tenant, admin, appID, "orders")
	targetTable := h.createTable(tenant, admin, appID, "customers")
	field := h.addDuplexField(tenant, admin, sourceTable, "related", targetTable)
	targetA := h.titleRecord(targetTable, tenant, admin, "Acme")
	targetB := h.titleRecord(targetTable, tenant, admin, "Beta")
	return h, duplexFixture{
		tenant: tenant, admin: admin, appID: appID, sourceTable: sourceTable,
		targetTable: targetTable, duplexField: field.ID, targetA: targetA, targetB: targetB,
	}
}

// addDuplexField creates one bidirectional relation field.
func (h *harness) addDuplexField(tenantID, userID, tableID, name, targetTableID string) data.Field {
	h.t.Helper()
	return h.addField(tenantID, userID, tableID, data.FieldInput{
		Name: name, Type: fieldtype.DuplexLink,
		Property: map[string]any{link.PropertyTargetTableID: targetTableID},
	})
}

// storedDuplex returns the stored id array of one duplex cell.
func (h *harness) storedDuplex(recordID, fieldID string) []string {
	h.t.Helper()
	raw, present := h.recordData(recordID)[fieldID]
	if !present {
		return nil
	}
	items, ok := raw.([]any)
	if !ok {
		h.t.Fatalf("stored duplex value is %T, want an array", raw)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			h.t.Fatalf("stored duplex member is %T, want a string", item)
		}
		out = append(out, text)
	}
	return out
}

// duplexSummaries returns the read shape of one duplex cell.
func (h *harness) duplexSummaries(data map[string]any, fieldID string) []map[string]any {
	h.t.Helper()
	raw, present := data[fieldID]
	if !present {
		return nil
	}
	items, ok := raw.([]any)
	if !ok {
		h.t.Fatalf("read duplex value is %T, want an array", raw)
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		object, ok := item.(map[string]any)
		if !ok {
			h.t.Fatalf("read duplex member is %T, want a summary object", item)
		}
		out = append(out, object)
	}
	return out
}

func TestDuplexFieldTypeDeclaration(t *testing.T) {
	reg := fieldtype.Default()
	if !reg.Exists(fieldtype.DuplexLink) {
		t.Fatal("the duplex relation type is not registered")
	}
	if got := reg.Kind(fieldtype.DuplexLink); got != fieldtype.KindLinkIDs {
		t.Fatalf("value kind = %q, want %q", got, fieldtype.KindLinkIDs)
	}
	if reg.CanBePrimary(fieldtype.DuplexLink) {
		t.Fatal("a duplex relation must not be the primary field")
	}
	if reg.CanBeUnique(fieldtype.DuplexLink) {
		t.Fatal("a duplex relation must not be unique")
	}
	if reg.Comparable(fieldtype.DuplexLink) {
		t.Fatal("a duplex relation must not be orderable")
	}
	for _, from := range []fieldtype.Type{fieldtype.Text, fieldtype.Link, fieldtype.MultiSelect} {
		if reg.CanConvert(from, fieldtype.DuplexLink) {
			t.Fatalf("%s must not convert to a duplex relation", from)
		}
	}
	if reg.CanConvert(fieldtype.DuplexLink, fieldtype.Text) {
		t.Fatal("a duplex relation must not convert to text")
	}
}

func TestDuplexFieldCreationAndRead(t *testing.T) {
	h, f := newDuplexFixture(t)
	field := h.fieldNamed(f.tenant, f.admin, f.sourceTable, "related")
	if field.Type != fieldtype.DuplexLink {
		t.Fatalf("type = %q, want %q", field.Type, fieldtype.DuplexLink)
	}
	if got := field.Property[link.PropertyTargetTableID]; got != f.targetTable {
		t.Fatalf("target_table_id = %v, want %q", got, f.targetTable)
	}

	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []any{f.targetB, f.targetA, f.targetB},
	})
	recordID, _ := created["id"].(string)
	// De-duplicated and ordered by target id: the write order is irrelevant.
	if got := h.storedDuplex(recordID, f.duplexField); !reflect.DeepEqual(got, []string{f.targetA, f.targetB}) {
		t.Fatalf("stored value = %v, want [%s %s]", got, f.targetA, f.targetB)
	}

	res := h.getRecord(f.sourceTable, recordID, f.tenant, f.admin)
	if res.status != http.StatusOK {
		t.Fatalf("get record: %d %s", res.status, res.raw)
	}
	summaries := h.duplexSummaries(dataOf(res.body), f.duplexField)
	if len(summaries) != 2 {
		t.Fatalf("summaries = %v", summaries)
	}
	if summaries[0]["id"] != f.targetA || summaries[0]["label"] != "Acme" || linkDangling(summaries[0]) {
		t.Fatalf("first summary = %v", summaries[0])
	}
	if summaries[1]["id"] != f.targetB || summaries[1]["label"] != "Beta" || linkDangling(summaries[1]) {
		t.Fatalf("second summary = %v", summaries[1])
	}
}

func TestDuplexWriteReplacesAndClearsTheSet(t *testing.T) {
	h, f := newDuplexFixture(t)
	created := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []any{f.targetA, f.targetB},
	})
	recordID, _ := created["id"].(string)
	version, ok := created["version"].(float64)
	if !ok {
		t.Fatalf("create response has no version: %v", created)
	}

	patched := h.patch("/v1/tables/"+f.sourceTable+"/records/"+recordID, map[string]any{
		"version": version, "data": map[string]any{f.duplexField: []any{f.targetB}},
	}, f.tenant, f.admin)
	if patched.status != http.StatusOK {
		t.Fatalf("patch: %d %s", patched.status, patched.raw)
	}
	if got := h.storedDuplex(recordID, f.duplexField); !reflect.DeepEqual(got, []string{f.targetB}) {
		t.Fatalf("stored value after patch = %v", got)
	}

	cleared := h.patch("/v1/tables/"+f.sourceTable+"/records/"+recordID, map[string]any{
		"version": version + 1, "data": map[string]any{f.duplexField: nil},
	}, f.tenant, f.admin)
	if cleared.status != http.StatusOK {
		t.Fatalf("clear: %d %s", cleared.status, cleared.raw)
	}
	if got := h.storedDuplex(recordID, f.duplexField); got != nil {
		t.Fatalf("stored value after clear = %v, want none", got)
	}
}

func TestDuplexFilterMatchesTheStoredSet(t *testing.T) {
	h, f := newDuplexFixture(t)
	both, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []any{f.targetA, f.targetB},
	})["id"].(string)
	onlyB, _ := h.mustCreate(f.sourceTable, f.tenant, f.admin, map[string]any{
		f.duplexField: []any{f.targetB},
	})["id"].(string)

	ids := h.queryIDs(f.sourceTable, f.tenant, f.admin, map[string]any{
		"field": f.duplexField, "op": "eq", "value": f.targetA,
	})
	if len(ids) != 1 || ids[0] != both {
		t.Fatalf("eq targetA matched %v, want [%s]", ids, both)
	}
	ids = h.queryIDs(f.sourceTable, f.tenant, f.admin, map[string]any{
		"field": f.duplexField, "op": "eq", "value": f.targetB,
	})
	if len(ids) != 2 || !containsID(ids, both) || !containsID(ids, onlyB) {
		t.Fatalf("eq targetB matched %v", ids)
	}
	ids = h.queryIDs(f.sourceTable, f.tenant, f.admin, map[string]any{
		"field": f.duplexField, "op": "has_member", "value": []any{f.targetA},
	})
	if len(ids) != 1 || ids[0] != both {
		t.Fatalf("has_member matched %v", ids)
	}
}

func TestDuplexFieldCannotBeSorted(t *testing.T) {
	h, f := newDuplexFixture(t)
	res := h.queryRecords(f.sourceTable, f.tenant, f.admin, map[string]any{
		"sort": []map[string]any{{"field": f.duplexField, "direction": "asc"}},
	})
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.sort_not_supported" {
		t.Fatalf("sort = %d %s", res.status, res.raw)
	}
}

func TestDuplexFieldTargetMustBeInTheSameApplication(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, admin := tnt.TenantID, tnt.UserID
	_, sourceTable := h.newApp(tenant, admin, "duplex-cross")
	_, otherTable := h.newApp(tenant, admin, "duplex-elsewhere")
	res := h.post("/v1/tables/"+sourceTable+"/fields", map[string]any{
		"name": "related", "type": string(fieldtype.DuplexLink),
		"property": map[string]any{link.PropertyTargetTableID: otherTable},
	}, tenant, admin)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("cross-application target = %d %s", res.status, res.raw)
	}
	fields := res.fields()
	if len(fields) != 1 {
		t.Fatalf("details.fields = %v", fields)
	}
	if item, _ := fields[0].(map[string]any); item["field"] != "property."+link.PropertyTargetTableID {
		t.Fatalf("details.fields[0] = %v", fields[0])
	}
}

func TestDuplexWriteRejectsAnInvisibleTargetRecord(t *testing.T) {
	h, f := newDuplexFixture(t)
	stranger := h.user(f.tenant, "duplex-stranger")
	h.scopedRole(f.tenant, f.admin, f.appID, f.sourceTable, stranger,
		map[string][]string{"record": {"read", "create", "update"}}, nil, nil)
	res := h.createRecord(f.sourceTable, f.tenant, stranger, map[string]any{f.duplexField: []any{f.targetA}})
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.link_target_invalid" {
		t.Fatalf("invisible target = %d %s", res.status, res.raw)
	}
}

func TestDuplexFieldTypeIsNotConvertible(t *testing.T) {
	h, f := newDuplexFixture(t)
	res := h.patch("/v1/tables/"+f.sourceTable+"/fields/"+f.duplexField, map[string]any{
		"type": string(fieldtype.Text),
	}, f.tenant, f.admin)
	if res.status != http.StatusConflict || res.code() != "field.type_mismatch" {
		t.Fatalf("duplex to text = %d %s", res.status, res.raw)
	}
	text := h.addField(f.tenant, f.admin, f.sourceTable, data.FieldInput{Name: "note", Type: fieldtype.Text})
	res = h.patch("/v1/tables/"+f.sourceTable+"/fields/"+text.ID, map[string]any{
		"type":     string(fieldtype.DuplexLink),
		"property": map[string]any{link.PropertyTargetTableID: f.targetTable},
	}, f.tenant, f.admin)
	if res.status != http.StatusConflict || res.code() != "field.type_mismatch" {
		t.Fatalf("text to duplex = %d %s", res.status, res.raw)
	}
}
