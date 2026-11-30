package records_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

func TestWriteOutsideRowPredicateIsForbidden(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	editor := h.user(tenant, "editor")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	status := h.addField(tenant, owner, tableID, data.FieldInput{
		Name: "状态", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "o1", Name: "Open"}, {ID: "o2", Name: "Closed"}},
	})
	h.roleWithScope(tenant, owner, appID, tableID, editor,
		map[string][]string{"record": {"read", "create", "update"}},
		map[string]any{"field": status.ID, "op": "eq", "value": "o1"}, nil)

	inside := h.createRecord(tableID, map[string]any{title.ID: "in", status.ID: "o1"}, tenant, editor)
	if inside.status != http.StatusCreated {
		t.Fatalf("inside scope status = %d body %s", inside.status, inside.raw)
	}
	outside := h.createRecord(tableID, map[string]any{title.ID: "out", status.ID: "o2"}, tenant, editor)
	if outside.status != http.StatusForbidden || outside.code() != "perm.row_forbidden" {
		t.Fatalf("status=%d code=%q body %s", outside.status, outside.code(), outside.raw)
	}
	// The owner is unrestricted and can move a row out of the editor's scope.
	closed := h.mustCreate(tableID, map[string]any{title.ID: "closed", status.ID: "o2"}, tenant, owner)
	update := h.patch("/v1/tables/"+tableID+"/records/"+closed.str("id"),
		map[string]any{"data": map[string]any{title.ID: "changed"}, "version": 1}, tenant, editor)
	if update.status != http.StatusForbidden || update.code() != "perm.row_forbidden" {
		t.Fatalf("update status=%d code=%q body %s", update.status, update.code(), update.raw)
	}
	// Moving a row out of the scope is rejected as well.
	open := h.mustCreate(tableID, map[string]any{title.ID: "open", status.ID: "o1"}, tenant, owner)
	move := h.patch("/v1/tables/"+tableID+"/records/"+open.str("id"),
		map[string]any{"data": map[string]any{status.ID: "o2"}, "version": 1}, tenant, editor)
	if move.status != http.StatusForbidden || move.code() != "perm.row_forbidden" {
		t.Fatalf("move status=%d code=%q body %s", move.status, move.code(), move.raw)
	}
}

func TestUnwritableFieldIsForbidden(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	editor := h.user(tenant, "editor")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	note := h.addField(tenant, owner, tableID, data.FieldInput{Name: "备注", Type: fieldtype.Text})
	h.roleWithScope(tenant, owner, appID, tableID, editor,
		map[string][]string{"record": {"read", "update"}},
		nil, map[string]any{note.ID: map[string]any{"write": false}})

	record := h.mustCreate(tableID, map[string]any{title.ID: "a", note.ID: "secret"}, tenant, owner)
	id := record.str("id")
	res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{note.ID: "hacked"}, "version": 1}, tenant, editor)
	if res.status != http.StatusForbidden || res.code() != "field.forbidden" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
	raw, _ := res.details()["fields"].([]any)
	if len(raw) != 1 || raw[0] != note.ID {
		t.Fatalf("details.fields = %v, want [%s]", raw, note.ID)
	}
	ok := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "b"}, "version": 1}, tenant, editor)
	if ok.status != http.StatusOK {
		t.Fatalf("writable field status = %d body %s", ok.status, ok.raw)
	}
}

func TestWriteWithoutBindingIsDenied(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	stranger := h.user(tenant, "stranger")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	res := h.createRecord(tableID, map[string]any{title.ID: "x"}, tenant, stranger)
	if res.status != http.StatusForbidden || res.code() != "perm.denied" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
}

func TestReadOnlyRoleCannotWrite(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	reader := h.user(tenant, "reader")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	h.roleWithScope(tenant, owner, appID, tableID, reader,
		map[string][]string{"record": {"read"}}, nil, nil)
	res := h.createRecord(tableID, map[string]any{title.ID: "x"}, tenant, reader)
	if res.status != http.StatusForbidden || res.code() != "perm.denied" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
}

func TestDeletedTableIsNotFound(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	_, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	if err := h.data.DeleteTable(h.ctx(tenant, owner), tableID); err != nil {
		t.Fatalf("delete table: %v", err)
	}
	res := h.createRecord(tableID, map[string]any{title.ID: "x"}, tenant, owner)
	if res.status != http.StatusNotFound {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
}
