package records_test

import (
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// writableFields reads the fields_writable member of a record payload. It
// fails when the member is absent, so a response that never computed the
// capability cannot pass by looking like an empty set.
func writableFields(t *testing.T, record map[string]any) []string {
	t.Helper()
	raw, present := record["fields_writable"]
	if !present {
		t.Fatalf("record carries no fields_writable: %v", record)
	}
	items, ok := raw.([]any)
	if !ok {
		t.Fatalf("fields_writable = %v (%T), want an array", raw, raw)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			t.Fatalf("fields_writable holds %v (%T), want field ids", item, item)
		}
		out = append(out, text)
	}
	return out
}

// canWrite reads the can_write member of a record payload. The member is
// required and boolean: a false value means "this row is read-only", and an
// absent member would make that indistinguishable from "not computed".
func canWrite(t *testing.T, record map[string]any) bool {
	t.Helper()
	raw, present := record["can_write"]
	if !present {
		t.Fatalf("record carries no can_write: %v", record)
	}
	flag, ok := raw.(bool)
	if !ok {
		t.Fatalf("can_write = %v (%T), want a boolean", raw, raw)
	}
	return flag
}

// listRecords reads one list page and returns its items.
func listRecords(t *testing.T, res apiResponse) []map[string]any {
	t.Helper()
	if res.status != http.StatusOK {
		t.Fatalf("list records status = %d body %s", res.status, res.raw)
	}
	items := res.list("items")
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		record, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("list item = %v (%T), want an object", item, item)
		}
		out = append(out, record)
	}
	return out
}

// TestFieldWritabilityMatchesFieldForbidden pins the field-level half: the set
// the read response publishes is exactly the set the write path accepts.
func TestFieldWritabilityMatchesFieldForbidden(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	editor := h.user(tenant, "editor")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	note := h.addField(tenant, owner, tableID, data.FieldInput{Name: "备注", Type: fieldtype.Text})
	h.roleWithScope(tenant, owner, appID, tableID, editor,
		map[string][]string{"record": {"read", "update"}}, nil,
		map[string]any{note.ID: map[string]any{"write": false}})

	record := h.mustCreate(tableID, map[string]any{title.ID: "a", note.ID: "secret"}, tenant, owner)
	id := record.str("id")
	got := h.get("/v1/tables/"+tableID+"/records/"+id, tenant, editor)
	if got.status != http.StatusOK {
		t.Fatalf("read status = %d body %s", got.status, got.raw)
	}
	if !canWrite(t, got.body) {
		t.Fatalf("the row is inside the scope and the editor may update it, can_write = false")
	}
	if fields := writableFields(t, got.body); !reflect.DeepEqual(fields, []string{title.ID}) {
		t.Fatalf("fields_writable = %v, want [%s]", fields, title.ID)
	}

	forbidden := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{note.ID: "hacked"}, "version": record.number("version")}, tenant, editor)
	if forbidden.status != http.StatusForbidden || forbidden.code() != "field.forbidden" {
		t.Fatalf("unwritable field status=%d code=%q body %s", forbidden.status, forbidden.code(), forbidden.raw)
	}
	rawFields, _ := forbidden.details()["fields"].([]any)
	if len(rawFields) != 1 || rawFields[0] != note.ID {
		t.Fatalf("details.fields = %v, want [%s]", rawFields, note.ID)
	}

	ok := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "b"}, "version": record.number("version")}, tenant, editor)
	if ok.status != http.StatusOK {
		t.Fatalf("writable field status = %d body %s", ok.status, ok.raw)
	}

	// A field the caller may not write never appears in the published set, so
	// the client can grey the cell out before it tries the write.
	if fields := writableFields(t, ok.body); !reflect.DeepEqual(fields, []string{title.ID}) {
		t.Fatalf("fields_writable after the write = %v, want [%s]", fields, title.ID)
	}
}

// TestFieldWritabilityExcludesServerAssigned keeps the field set in step with
// the normalizer: a server-maintained cell is 422 field.readonly, not 403, and
// must not be advertised as writable.
func TestFieldWritabilityExcludesServerAssigned(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	editor := h.user(tenant, "editor")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	auto := h.addField(tenant, owner, tableID, data.FieldInput{Name: "编号", Type: fieldtype.AutoNumber})
	createdAt := h.fieldByName(tenant, owner, tableID, "创建时间")
	updatedAt := h.fieldByName(tenant, owner, tableID, "更新时间")
	createdBy := h.fieldByName(tenant, owner, tableID, "创建人")
	h.roleWithScope(tenant, owner, appID, tableID, editor,
		map[string][]string{"record": {"read", "create", "update"}}, nil, nil)

	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, owner)
	id := record.str("id")
	got := h.get("/v1/tables/"+tableID+"/records/"+id, tenant, editor)
	if got.status != http.StatusOK {
		t.Fatalf("read status = %d body %s", got.status, got.raw)
	}
	fields := writableFields(t, got.body)
	server := map[string]string{
		auto.ID:      "自动编号",
		createdAt.ID: "创建时间",
		updatedAt.ID: "更新时间",
		createdBy.ID: "创建人",
	}
	for _, fieldID := range fields {
		if name, bad := server[fieldID]; bad {
			t.Fatalf("fields_writable advertises the server-assigned field %s (%s): %v", fieldID, name, fields)
		}
	}
	if !slices.Contains(fields, title.ID) {
		t.Fatalf("fields_writable = %v, want it to hold the title %s", fields, title.ID)
	}

	for fieldID, name := range server {
		res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{fieldID: "x"}, "version": record.number("version")}, tenant, editor)
		if res.status != http.StatusUnprocessableEntity || res.code() != "field.readonly" {
			t.Fatalf("write to %s (%s): status=%d code=%q body %s; want 422 field.readonly",
				fieldID, name, res.status, res.code(), res.raw)
		}
	}
}

// TestRowWritabilityMatchesWriteDecision pins the row-level half: a row the
// list returns is inside the read scope, and the same predicate decides both
// visibility and writability.
func TestRowWritabilityMatchesWriteDecision(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	unrestricted := h.user(tenant, "unrestricted")
	scopedUser := h.user(tenant, "scoped")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	status := h.addField(tenant, owner, tableID, data.FieldInput{
		Name: "状态", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "o1", Name: "Open"}, {ID: "o2", Name: "Closed"}},
	})
	h.roleWithScope(tenant, owner, appID, tableID, unrestricted,
		map[string][]string{"record": {"read", "update"}}, nil, nil)
	h.roleWithScope(tenant, owner, appID, tableID, scopedUser,
		map[string][]string{"record": {"read", "update"}},
		map[string]any{"field": status.ID, "op": "eq", "value": "o1"}, nil)

	open := h.mustCreate(tableID, map[string]any{title.ID: "open", status.ID: "o1"}, tenant, owner)
	closed := h.mustCreate(tableID, map[string]any{title.ID: "closed", status.ID: "o2"}, tenant, owner)

	// Without a predicate every visible row is writable.
	page := listRecords(t, h.get("/v1/tables/"+tableID+"/records", tenant, unrestricted))
	if len(page) != 2 {
		t.Fatalf("unrestricted list = %d rows, want 2", len(page))
	}
	for _, item := range page {
		if !canWrite(t, item) {
			t.Fatalf("unrestricted reader sees %v but cannot write it", item["id"])
		}
	}

	// A predicate hides the out-of-scope row instead of publishing it as
	// read-only: can_write is not a substitute for invisibility.
	scopedPage := listRecords(t, h.get("/v1/tables/"+tableID+"/records", tenant, scopedUser))
	if len(scopedPage) != 1 {
		t.Fatalf("scoped list = %d rows, want only the open row", len(scopedPage))
	}
	if scopedPage[0]["id"] != open.str("id") {
		t.Fatalf("scoped list returned %v, want %s", scopedPage[0]["id"], open.str("id"))
	}
	if !canWrite(t, scopedPage[0]) {
		t.Fatalf("the visible open row is outside the writable scope: can_write = false")
	}
	hidden := h.get("/v1/tables/"+tableID+"/records/"+closed.str("id"), tenant, scopedUser)
	if hidden.status != http.StatusNotFound {
		t.Fatalf("out-of-scope row status = %d body %s, want 404", hidden.status, hidden.raw)
	}
	// The filtered query is the same read pipeline and answers the same way.
	queried := listRecords(t, h.post("/v1/tables/"+tableID+"/records:query", map[string]any{}, tenant, scopedUser))
	if len(queried) != 1 || queried[0]["id"] != open.str("id") {
		t.Fatalf("scoped query = %v, want only %s", queried, open.str("id"))
	}
	if !canWrite(t, queried[0]) {
		t.Fatalf("the :query response reports the visible row read-only")
	}
	// The published capability is the write decision: the same row accepts the
	// update it promised.
	if res := h.patch("/v1/tables/"+tableID+"/records/"+open.str("id"),
		map[string]any{"data": map[string]any{title.ID: "renamed"}, "version": open.number("version")}, tenant, scopedUser); res.status != http.StatusOK {
		t.Fatalf("update of the writable row status = %d body %s", res.status, res.raw)
	}
}

// TestWritabilityRequiresUpdateAction closes the degenerate direction: a
// description without record:update (or without record:read) never publishes a
// writable row, and the write is refused by the action check, not the row check.
func TestWritabilityRequiresUpdateAction(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	reader := h.user(tenant, "reader")
	updater := h.user(tenant, "updater")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	h.roleWithScope(tenant, owner, appID, tableID, reader,
		map[string][]string{"record": {"read"}}, nil, nil)
	h.roleWithScope(tenant, owner, appID, tableID, updater,
		map[string][]string{"record": {"update"}}, nil, nil)
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, owner)
	id := record.str("id")

	got := h.get("/v1/tables/"+tableID+"/records/"+id, tenant, reader)
	if got.status != http.StatusOK {
		t.Fatalf("reader status = %d body %s", got.status, got.raw)
	}
	if canWrite(t, got.body) {
		t.Fatalf("a read-only role was told it can write the row")
	}
	if fields := writableFields(t, got.body); len(fields) != 0 {
		t.Fatalf("fields_writable = %v for a read-only role, want []", fields)
	}
	page := listRecords(t, h.get("/v1/tables/"+tableID+"/records", tenant, reader))
	for _, item := range page {
		if canWrite(t, item) {
			t.Fatalf("read-only role: list item %v publishes can_write=true", item["id"])
		}
	}
	res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "b"}, "version": record.number("version")}, tenant, reader)
	if res.status != http.StatusForbidden || res.code() != "perm.denied" {
		t.Fatalf("read-only write status=%d code=%q body %s; want 403 perm.denied", res.status, res.code(), res.raw)
	}

	// A create-only role publishes writable fields but no writable row: the two
	// axes are independent, because the field set is the set the write path
	// accepts (a create writes those cells) while can_write asks about updating
	// this row. The frontend reads can_write && the field membership.
	creator := h.user(tenant, "creator")
	h.roleWithScope(tenant, owner, appID, tableID, creator,
		map[string][]string{"record": {"read", "create"}}, nil, nil)
	created := h.get("/v1/tables/"+tableID+"/records/"+id, tenant, creator)
	if created.status != http.StatusOK {
		t.Fatalf("create-only reader status = %d body %s", created.status, created.raw)
	}
	if canWrite(t, created.body) {
		t.Fatalf("a create-only role was told it can update the row")
	}
	if fields := writableFields(t, created.body); len(fields) == 0 {
		t.Fatalf("create-only role: fields_writable is empty, want the fields a create may write")
	}
	if denied := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "b"}, "version": record.number("version")}, tenant, creator); denied.code() != "perm.denied" {
		t.Fatalf("create-only update code = %q body %s; want perm.denied", denied.code(), denied.raw)
	}

	// An update-only role cannot read, so it cannot even ask the question: no
	// description built for a write can leak a can_write=true payload.
	denied := h.get("/v1/tables/"+tableID+"/records/"+id, tenant, updater)
	if denied.status != http.StatusForbidden || denied.code() != "perm.denied" {
		t.Fatalf("update-only read status=%d code=%q body %s; want 403 perm.denied",
			denied.status, denied.code(), denied.raw)
	}
}

// TestWritabilityDriftIsBounded states the three invariants the contract
// promises: a false capability is never contradicted, a true one holds for the
// cells it publishes, and moving a row out of the predicate is the documented
// direction the client converges from.
func TestWritabilityDriftIsBounded(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	owner := h.user(tenant, "owner")
	reader := h.user(tenant, "reader")
	scoped := h.user(tenant, "scoped")
	appID, tableID := h.newApp(tenant, owner, "app")
	title := h.fieldByName(tenant, owner, tableID, "标题")
	note := h.addField(tenant, owner, tableID, data.FieldInput{Name: "备注", Type: fieldtype.Text})
	qty := h.addField(tenant, owner, tableID, data.FieldInput{Name: "数量", Type: fieldtype.Number})
	status := h.addField(tenant, owner, tableID, data.FieldInput{
		Name: "状态", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "o1", Name: "Open"}, {ID: "o2", Name: "Closed"}},
	})
	h.roleWithScope(tenant, owner, appID, tableID, reader,
		map[string][]string{"record": {"read"}}, nil, nil)
	h.roleWithScope(tenant, owner, appID, tableID, scoped,
		map[string][]string{"record": {"read", "update"}},
		map[string]any{"field": status.ID, "op": "eq", "value": "o1"},
		map[string]any{note.ID: map[string]any{"write": false}})

	// I1: can_write=false (the reader has no update action) and an update that
	// does not touch the predicate is refused.
	t.Run("I1-false-capability-is-refused", func(t *testing.T) {
		row := h.mustCreate(tableID, map[string]any{title.ID: "i1", status.ID: "o1"}, tenant, owner)
		id := row.str("id")
		got := h.get("/v1/tables/"+tableID+"/records/"+id, tenant, reader)
		if canWrite(t, got.body) {
			t.Fatalf("read-only role: can_write = true")
		}
		res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{title.ID: "changed"}, "version": row.number("version")}, tenant, reader)
		if res.status != http.StatusForbidden || res.code() != "perm.denied" {
			t.Fatalf("status=%d code=%q body %s; want 403 perm.denied", res.status, res.code(), res.raw)
		}
	})

	// I2: can_write=true plus only the published fields must be accepted.
	t.Run("I2-true-capability-is-accepted", func(t *testing.T) {
		row := h.mustCreate(tableID, map[string]any{title.ID: "i2", status.ID: "o1"}, tenant, owner)
		id := row.str("id")
		got := h.get("/v1/tables/"+tableID+"/records/"+id, tenant, scoped)
		if !canWrite(t, got.body) {
			t.Fatalf("the visible row: can_write = false")
		}
		fields := writableFields(t, got.body)
		for _, fieldID := range []string{title.ID, qty.ID} {
			if !slices.Contains(fields, fieldID) {
				t.Fatalf("fields_writable = %v, want it to hold %s", fields, fieldID)
			}
		}
		if slices.Contains(fields, note.ID) {
			t.Fatalf("fields_writable = %v advertises the denied field %s", fields, note.ID)
		}
		// Every published field, not just the first one, is accepted.
		res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{title.ID: "renamed", qty.ID: 7}, "version": row.number("version")}, tenant, scoped)
		if res.status != http.StatusOK {
			t.Fatalf("status=%d body %s; want 200", res.status, res.raw)
		}
	})

	// I3: a change to a predicate field that leaves the scope is the allowed
	// direction: the client converges on the next read, where the row is gone.
	t.Run("I3-leaving-the-scope-is-allowed", func(t *testing.T) {
		row := h.mustCreate(tableID, map[string]any{title.ID: "i3", status.ID: "o1"}, tenant, owner)
		id := row.str("id")
		got := h.get("/v1/tables/"+tableID+"/records/"+id, tenant, scoped)
		if !canWrite(t, got.body) {
			t.Fatalf("the current value is inside the scope: can_write = false")
		}
		res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{status.ID: "o2"}, "version": row.number("version")}, tenant, scoped)
		if res.status != http.StatusForbidden || res.code() != "perm.row_forbidden" {
			t.Fatalf("status=%d code=%q body %s; want 403 perm.row_forbidden", res.status, res.code(), res.raw)
		}
		// The refused write stored nothing, so the row stays where it was; the
		// capability is still the truth of the current values.
		after := h.get("/v1/tables/"+tableID+"/records/"+id, tenant, scoped)
		if after.status != http.StatusOK {
			t.Fatalf("the refused move changed the row: status=%d body %s", after.status, after.raw)
		}
		if !canWrite(t, after.body) {
			t.Fatalf("the unchanged row is reported read-only after a refused move")
		}
		// When another writer moves the row out of the scope, the next read
		// drops it: the client converges on invisibility, never on a stale
		// can_write=true for a row it may no longer touch.
		if moved := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{status.ID: "o2"}, "version": row.number("version")}, tenant, owner); moved.status != http.StatusOK {
			t.Fatalf("owner move status=%d body %s", moved.status, moved.raw)
		}
		dropped := h.get("/v1/tables/"+tableID+"/records/"+id, tenant, scoped)
		if dropped.status != http.StatusNotFound {
			t.Fatalf("the row left the scope but is still readable: status=%d body %s", dropped.status, dropped.raw)
		}
	})
}
