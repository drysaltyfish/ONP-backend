package query_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// readerFixture adds a second user that may read the table but not one field.
type readerFixture struct {
	fixture
	reader string
	secret string
	title  string
}

func newReaderFixture(t *testing.T, h *harness) readerFixture {
	t.Helper()
	f := newFixture(t, h)
	secret := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "secret", Type: fieldtype.Text})
	title := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "note", Type: fieldtype.Text})
	reader := h.user(f.tenant, "reader-"+testIDs.New())
	h.scopedRole(f.tenant, f.owner, f.app, f.table, reader,
		map[string][]string{"record": {"read"}},
		nil,
		map[string]any{secret.ID: map[string]any{"read": false}})
	return readerFixture{fixture: f, reader: reader, secret: secret.ID, title: title.ID}
}

// TestGetRecordReturnsTheRecordForAReader pins the happy path: full data, the
// version and no omitted fields for a caller that may read everything.
func TestGetRecordReturnsTheRecordForAReader(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	record := h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "alpha"})
	id := record["id"].(string)

	res := h.get("/v1/tables/"+f.table+"/records/"+id, f.tenant, f.owner)
	if res.status != http.StatusOK {
		t.Fatalf("get = %d %s", res.status, res.raw)
	}
	if res.body["id"] != id {
		t.Fatalf("id = %v", res.body["id"])
	}
	if version, _ := res.body["version"].(float64); version != 1 {
		t.Fatalf("version = %v", res.body["version"])
	}
	if got := dataOf(res.body)[f.primary]; got != "alpha" {
		t.Fatalf("data = %v", dataOf(res.body))
	}
	if omitted, present := res.body["fields_omitted"]; present && omitted != nil {
		t.Fatalf("readable record must not omit fields: %v", omitted)
	}
}

// TestGetRecordTrimsUnreadableFields checks the key really disappears and that
// fields_omitted lists it in field ID order.
func TestGetRecordTrimsUnreadableFields(t *testing.T) {
	h := newHarness(t)
	rf := newReaderFixture(t, h)
	record := h.mustCreate(rf.table, rf.tenant, rf.owner, map[string]any{
		rf.primary: "alpha", rf.secret: "classified", rf.title: "visible",
	})
	id := record["id"].(string)

	res := h.get("/v1/tables/"+rf.table+"/records/"+id, rf.tenant, rf.reader)
	if res.status != http.StatusOK {
		t.Fatalf("get = %d %s", res.status, res.raw)
	}
	if _, leaked := dataOf(res.body)[rf.secret]; leaked {
		t.Fatalf("unreadable field leaked: %v", dataOf(res.body))
	}
	if dataOf(res.body)[rf.title] != "visible" {
		t.Fatalf("readable field missing: %v", dataOf(res.body))
	}
	omitted := stringsOf(res.body["fields_omitted"])
	if len(omitted) != 1 || omitted[0] != rf.secret {
		t.Fatalf("fields_omitted = %v, want [%s]", omitted, rf.secret)
	}
}

// TestGetRecordFieldsSelection narrows the payload to the explicit selection.
func TestGetRecordFieldsSelection(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	record := h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "alpha"})
	id := record["id"].(string)

	res := h.get("/v1/tables/"+f.table+"/records/"+id+"?fields="+f.primary, f.tenant, f.owner)
	if res.status != http.StatusOK {
		t.Fatalf("get = %d %s", res.status, res.raw)
	}
	data := dataOf(res.body)
	if len(data) != 1 || data[f.primary] != "alpha" {
		t.Fatalf("selected data = %v", data)
	}
}

// TestGetRecordRejectsFieldsWithoutLeakingExistence checks the three field
// selection failures: malformed is 422, and both an absent field and an
// unreadable one are the same 403.
func TestGetRecordRejectsFieldsWithoutLeakingExistence(t *testing.T) {
	h := newHarness(t)
	rf := newReaderFixture(t, h)
	record := h.mustCreate(rf.table, rf.tenant, rf.owner, map[string]any{
		rf.primary: "alpha", rf.secret: "classified",
	})
	id := record["id"].(string)

	malformed := h.get("/v1/tables/"+rf.table+"/records/"+id+"?fields=not-a-field", rf.tenant, rf.owner)
	if malformed.status != 422 || malformed.code() != "validation.invalid" {
		t.Fatalf("malformed field = %d %s", malformed.status, malformed.raw)
	}
	forbidden := h.get("/v1/tables/"+rf.table+"/records/"+id+"?fields="+rf.secret, rf.tenant, rf.reader)
	if forbidden.status != 403 || forbidden.code() != "field.forbidden" {
		t.Fatalf("unreadable field = %d %s", forbidden.status, forbidden.raw)
	}
	if _, present := dataOf(forbidden.body)[rf.primary]; present {
		t.Fatalf("a rejected selection must not return partial data: %s", forbidden.raw)
	}
	absent := "01HX0000000000000000000099"
	probe := h.get("/v1/tables/"+rf.table+"/records/"+id+"?fields="+absent, rf.tenant, rf.reader)
	if probe.status != 403 || probe.code() != "field.forbidden" {
		t.Fatalf("absent field = %d %s", probe.status, probe.raw)
	}
}

// TestGetRecordHidesRowsOutsideTheReadPredicate keeps the row predicate of the
// authorization slice authoritative for the single read.
func TestGetRecordHidesRowsOutsideTheReadPredicate(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	reader := h.user(f.tenant, "scoped-"+testIDs.New())
	mine := h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "mine"})
	other := h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "other"})
	h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "third"})
	_ = mine

	// The predicate compares the creator system field against the reader.
	creatorField := systemField(t, h, f, fieldtype.CreatedBy)
	h.scopedRole(f.tenant, f.owner, f.app, f.table, reader,
		map[string][]string{"record": {"read"}},
		map[string]any{"field": creatorField, "op": "eq", "value": reader},
		nil)

	otherID := other["id"].(string)
	if res := h.get("/v1/tables/"+f.table+"/records/"+otherID, f.tenant, reader); res.status != http.StatusNotFound {
		t.Fatalf("row outside the predicate = %d %s", res.status, res.raw)
	}
	if res := h.get("/v1/tables/"+f.table+"/records?fields=x", f.tenant, reader); res.status == http.StatusOK && len(res.items()) != 0 {
		t.Fatalf("list must apply the same predicate: %v", recordIDs(res))
	}
}

func systemField(t *testing.T, h *harness, f fixture, kind fieldtype.Type) string {
	t.Helper()
	fields, err := h.data.ListFields(h.ctx(f.tenant, f.owner), f.table)
	if err != nil {
		t.Fatalf("list fields: %v", err)
	}
	for _, field := range fields {
		if field.Type == kind {
			return field.ID
		}
	}
	t.Fatalf("no %s field on the table", kind)
	return ""
}
