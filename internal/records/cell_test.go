package records_test

import (
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/records"
)

func TestApplyCellStrictRejectsStaleVersion(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)

	_, err := h.records.ApplyCell(h.ctx(tenant, user), records.ApplyCellRequest{
		TableID: tableID, RecordID: record.str("id"), FieldID: title.ID,
		BaseVersion: 5, Value: "b", Mode: records.CellStrict,
	})
	typed, ok := errs.As(err)
	if !ok || typed.Status != http.StatusConflict || typed.Code != "record.version_conflict" {
		t.Fatalf("err = %v", err)
	}
	if got := h.recordData(record.str("id"))[title.ID]; got != "a" {
		t.Fatalf("value = %v, want a", got)
	}
}

func TestApplyCellStrictWritesOperationAndAudit(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)

	result, err := h.records.ApplyCell(h.ctx(tenant, user), records.ApplyCellRequest{
		TableID: tableID, RecordID: record.str("id"), FieldID: title.ID,
		BaseVersion: 1, Value: "b", Mode: records.CellStrict,
	})
	if err != nil {
		t.Fatalf("apply cell: %v", err)
	}
	if result.Version != 2 || result.Seq != 2 || result.PreviousValue != "a" || result.Value != "b" {
		t.Fatalf("result = %+v", result)
	}
	if result.Overwritten {
		t.Fatalf("strict write must not report an overwrite")
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1 AND kind='cell_write'", tableID); got != 2 {
		t.Fatalf("operations = %d, want 2", got)
	}
	if got := h.countRows("SELECT count(*) FROM audit_logs WHERE action='record.update'"); got != 1 {
		t.Fatalf("audit rows = %d, want 1", got)
	}
}

func TestApplyCellLWWOverwritesAndReportsPrevious(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "base"}, tenant, user)
	id := record.str("id")
	// Another writer moves the record to version 2.
	if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
		map[string]any{"data": map[string]any{title.ID: "server"}, "version": 1}, tenant, user); res.status != http.StatusOK {
		t.Fatalf("update status = %d body %s", res.status, res.raw)
	}
	result, err := h.records.ApplyCell(h.ctx(tenant, user), records.ApplyCellRequest{
		TableID: tableID, RecordID: id, FieldID: title.ID,
		BaseVersion: 1, Value: "client", Mode: records.CellLWW,
	})
	if err != nil {
		t.Fatalf("apply cell: %v", err)
	}
	if !result.Overwritten {
		t.Fatalf("lww write must report an overwrite: %+v", result)
	}
	if result.PreviousValue != "server" || result.Value != "client" || result.Version != 3 {
		t.Fatalf("result = %+v", result)
	}
	if got := h.recordData(id)[title.ID]; got != "client" {
		t.Fatalf("stored = %v", got)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1 AND kind='cell_write'", tableID); got != 3 {
		t.Fatalf("operations = %d, want 3", got)
	}
}

func TestApplyCellClientOpIsIdempotent(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)

	req := records.ApplyCellRequest{
		TableID: tableID, RecordID: record.str("id"), FieldID: title.ID,
		BaseVersion: 1, Value: "b", ClientOpID: "op-1", Mode: records.CellLWW,
	}
	first, err := h.records.ApplyCell(h.ctx(tenant, user), req)
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	second, err := h.records.ApplyCell(h.ctx(tenant, user), req)
	if err != nil {
		t.Fatalf("replay apply: %v", err)
	}
	if second.Seq != first.Seq || second.Version != first.Version {
		t.Fatalf("replay allocated a new operation: first=%+v second=%+v", first, second)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1 AND client_op_id='op-1'", tableID); got != 1 {
		t.Fatalf("client operation rows = %d, want 1", got)
	}
	if table := h.tableRow(tableID); table.Seq != 2 {
		t.Fatalf("table seq = %d, want 2", table.Seq)
	}
}

func TestApplyCellRejectsDeletedRecordAndSystemField(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	createdTime := h.fieldByName(tenant, user, tableID, "创建时间")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)

	_, err := h.records.ApplyCell(h.ctx(tenant, user), records.ApplyCellRequest{
		TableID: tableID, RecordID: record.str("id"), FieldID: createdTime.ID,
		BaseVersion: 1, Value: "x", Mode: records.CellLWW,
	})
	typed, ok := errs.As(err)
	if !ok || typed.Code != "field.readonly" {
		t.Fatalf("err = %v", err)
	}
	if res := h.delete("/v1/tables/"+tableID+"/records/"+record.str("id"), tenant, user); res.status != http.StatusNoContent {
		t.Fatalf("delete status = %d body %s", res.status, res.raw)
	}
	_, err = h.records.ApplyCell(h.ctx(tenant, user), records.ApplyCellRequest{
		TableID: tableID, RecordID: record.str("id"), FieldID: title.ID,
		BaseVersion: 2, Value: "b", Mode: records.CellLWW,
	})
	typed, ok = errs.As(err)
	if !ok || typed.Status != http.StatusNotFound {
		t.Fatalf("err = %v", err)
	}
}

func TestFieldValueAtVersion(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	note := h.addField(tenant, user, tableID, data.FieldInput{Name: "备注", Type: fieldtype.Text})
	record := h.mustCreate(tableID, map[string]any{title.ID: "v1"}, tenant, user)
	id := record.str("id")
	for index, value := range []string{"v2", "v3"} {
		version := index + 1
		if res := h.patch("/v1/tables/"+tableID+"/records/"+id,
			map[string]any{"data": map[string]any{title.ID: value}, "version": version}, tenant, user); res.status != http.StatusOK {
			t.Fatalf("update %d status = %d body %s", index, res.status, res.raw)
		}
	}
	cases := []struct {
		version int64
		want    any
		found   bool
	}{
		{1, "v1", true},
		{2, "v2", true},
		{3, "v3", true},
		{4, nil, false},
		{0, nil, false},
	}
	for _, tc := range cases {
		got, err := h.records.FieldValueAtVersion(h.ctx(tenant, user), tableID, id, title.ID, tc.version)
		if err != nil {
			t.Fatalf("version %d: %v", tc.version, err)
		}
		if got.Found != tc.found {
			t.Fatalf("version %d found = %v, want %v", tc.version, got.Found, tc.found)
		}
		if tc.found && got.Value != tc.want {
			t.Fatalf("version %d value = %v, want %v", tc.version, got.Value, tc.want)
		}
	}
	// A field that never held a value is empty at every version.
	empty, err := h.records.FieldValueAtVersion(h.ctx(tenant, user), tableID, id, note.ID, 2)
	if err != nil {
		t.Fatalf("empty field: %v", err)
	}
	if !empty.Found || empty.Value != nil {
		t.Fatalf("empty field = %+v", empty)
	}
}
