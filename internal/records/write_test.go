package records_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// diagFields lists the field IDs reported by details.fields[].
func diagFields(details map[string]any) []string {
	raw, _ := details["fields"].([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if field, ok := entry["field"].(string); ok {
			out = append(out, field)
		}
	}
	return out
}

func TestCreateRecordWritesVersionOneAndSideEffects(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	createdTime := h.fieldByName(tenant, user, tableID, "创建时间")

	res := h.createRecord(tableID, map[string]any{title.ID: "hello"}, tenant, user)
	if res.status != http.StatusCreated {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	if res.str("id") == "" || res.str("table_id") != tableID {
		t.Fatalf("unexpected identity: %s", res.raw)
	}
	if res.number("version") != 1 {
		t.Fatalf("version = %d, want 1", res.number("version"))
	}
	cellData := res.obj("data")
	if cellData[title.ID] != "hello" {
		t.Fatalf("title = %v", cellData[title.ID])
	}
	if cellData[createdTime.ID] != "2025-05-01T09:00:00Z" {
		t.Fatalf("created_time = %v", cellData[createdTime.ID])
	}

	table := h.tableRow(tableID)
	if table.Seq != 1 || table.RecordCount != 1 {
		t.Fatalf("table seq=%d record_count=%d, want 1/1", table.Seq, table.RecordCount)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1", tableID); got != 1 {
		t.Fatalf("operations = %d, want 1", got)
	}
	if got := h.countRows("SELECT count(*) FROM audit_logs WHERE action='record.create' AND resource_id=$1", res.str("id")); got != 1 {
		t.Fatalf("audit rows = %d, want 1", got)
	}
	if events := h.publisher.list(); len(events) != 1 || events[0].Seq != 1 || events[0].FieldID != title.ID {
		t.Fatalf("broadcast events = %+v", events)
	}
	if got := h.operationStatus(tableID); len(got) != 1 || got[0] != "broadcast" {
		t.Fatalf("broadcast status = %v, want [broadcast]", got)
	}
}

func TestCreateRecordValidationMatrix(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")

	shortText := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "短文本", Type: fieldtype.Text, Property: map[string]any{"max_length": int64(5)},
	})
	number := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "数字", Type: fieldtype.Number,
		Property: map[string]any{"precision": int64(2), "min": "1", "max": "100"},
	})
	single := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "单选", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "o1", Name: "A"}, {ID: "o2", Name: "B"}},
	})
	multi := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "多选", Type: fieldtype.MultiSelect,
		Options: []fieldtype.Option{{ID: "m1", Name: "X"}, {ID: "m2", Name: "Y"}},
	})
	date := h.addField(tenant, user, tableID, data.FieldInput{Name: "日期", Type: fieldtype.Date})
	checkbox := h.addField(tenant, user, tableID, data.FieldInput{Name: "勾选", Type: fieldtype.Checkbox})
	person := h.addField(tenant, user, tableID, data.FieldInput{Name: "人员", Type: fieldtype.User})
	phone := h.addField(tenant, user, tableID, data.FieldInput{Name: "电话", Type: fieldtype.Phone})
	link := h.addField(tenant, user, tableID, data.FieldInput{Name: "链接", Type: fieldtype.URL})

	cases := []struct {
		name  string
		field data.Field
		value any
	}{
		{"text type", shortText, 5},
		{"text length", shortText, "123456"},
		{"number type", number, "abc"},
		{"number precision", number, "1.234"},
		{"number range", number, "101"},
		{"single select option", single, "missing"},
		{"multi select shape", multi, "m1"},
		{"multi select option", multi, []string{"missing"}},
		{"date format", date, "not-a-date"},
		{"checkbox type", checkbox, "yes"},
		{"user type", person, 5},
		{"phone shape", phone, "abc"},
		{"url scheme", link, "ftp://example.test"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := h.createRecord(tableID, map[string]any{tc.field.ID: tc.value}, tenant, user)
			if res.status != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d body %s", res.status, res.raw)
			}
			if res.code() != "validation.invalid" {
				t.Fatalf("code = %q body %s", res.code(), res.raw)
			}
			if fields := diagFields(res.details()); len(fields) != 1 || fields[0] != tc.field.ID {
				t.Fatalf("details.fields = %v, want [%s]", fields, tc.field.ID)
			}
		})
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 0 {
		t.Fatalf("rejected writes left %d records", got)
	}
}

func TestCreateRecordRejectsUnknownField(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	res := h.createRecord(tableID, map[string]any{"nope": "x"}, tenant, user)
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
	if fields := diagFields(res.details()); len(fields) != 1 || fields[0] != "nope" {
		t.Fatalf("details.fields = %v", fields)
	}
}

func TestCreateRecordRequiredField(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	required := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "必填", Type: fieldtype.Text, Required: true,
	})
	res := h.createRecord(tableID, map[string]any{}, tenant, user)
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	if fields := diagFields(res.details()); len(fields) != 1 || fields[0] != required.ID {
		t.Fatalf("details.fields = %v, want [%s]", fields, required.ID)
	}
	if ok := h.createRecord(tableID, map[string]any{required.ID: "x"}, tenant, user); ok.status != http.StatusCreated {
		t.Fatalf("valid create status = %d body %s", ok.status, ok.raw)
	}
}

func TestCreateRecordRejectsForeignTenantUser(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	other := h.tenant("other")
	user := h.user(tenant, "alice")
	foreign := h.user(other, "bob")
	_, tableID := h.newApp(tenant, user, "app")
	person := h.addField(tenant, user, tableID, data.FieldInput{Name: "人员", Type: fieldtype.User})

	res := h.createRecord(tableID, map[string]any{person.ID: foreign}, tenant, user)
	if res.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	if fields := diagFields(res.details()); len(fields) != 1 || fields[0] != person.ID {
		t.Fatalf("details.fields = %v", fields)
	}
	local := h.createRecord(tableID, map[string]any{person.ID: user}, tenant, user)
	if local.status != http.StatusCreated {
		t.Fatalf("local user status = %d body %s", local.status, local.raw)
	}
}

func TestNumberPrecisionRoundTrip(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	number := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "精确", Type: fieldtype.Number, Property: map[string]any{"precision": int64(6)},
	})
	// A value that float64 cannot represent exactly must survive as text.
	const exact = "0.123456"
	res := h.createRecord(tableID, map[string]any{number.ID: exact}, tenant, user)
	if res.status != http.StatusCreated {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	if got := res.obj("data")[number.ID]; got != exact {
		t.Fatalf("stored %v, want %s", got, exact)
	}
	stored := h.recordData(res.str("id"))
	if stored[number.ID] != exact {
		t.Fatalf("database value %v, want %s", stored[number.ID], exact)
	}
	// 0.1 and 0.2 are exact as text; no binary floating point is involved.
	sum := h.createRecord(tableID, map[string]any{number.ID: "0.300000"}, tenant, user)
	if got := sum.obj("data")[number.ID]; got != "0.3" {
		t.Fatalf("normalized %v, want 0.3", got)
	}
	// Trailing zeros are normalized away.
	zero := h.createRecord(tableID, map[string]any{number.ID: "1.2300"}, tenant, user)
	if got := zero.obj("data")[number.ID]; got != "1.23" {
		t.Fatalf("normalized %v, want 1.23", got)
	}
	// Beyond the configured precision the field rejects the value.
	tooPrecise := h.createRecord(tableID, map[string]any{number.ID: "0.30000000000000004"}, tenant, user)
	if tooPrecise.status != http.StatusUnprocessableEntity {
		t.Fatalf("over-precision status = %d body %s", tooPrecise.status, tooPrecise.raw)
	}
}

func TestMultiSelectDeduplicates(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	multi := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "多选", Type: fieldtype.MultiSelect,
		Options: []fieldtype.Option{{ID: "m1", Name: "X"}, {ID: "m2", Name: "Y"}},
	})
	res := h.createRecord(tableID, map[string]any{multi.ID: []string{"m1", "m1", "m2"}}, tenant, user)
	if res.status != http.StatusCreated {
		t.Fatalf("status = %d body %s", res.status, res.raw)
	}
	raw, _ := json.Marshal(res.obj("data")[multi.ID])
	if string(raw) != `["m1","m2"]` {
		t.Fatalf("multi select = %s", raw)
	}
}

func TestSystemFieldsAreReadOnly(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	createdTime := h.fieldByName(tenant, user, tableID, "创建时间")
	autoNumber := h.addField(tenant, user, tableID, data.FieldInput{Name: "编号", Type: fieldtype.AutoNumber})

	for _, field := range []data.Field{createdTime, autoNumber} {
		res := h.createRecord(tableID, map[string]any{field.ID: "x"}, tenant, user)
		if res.status != http.StatusUnprocessableEntity || res.code() != "field.readonly" {
			t.Fatalf("field %s: status=%d code=%q body %s", field.ID, res.status, res.code(), res.raw)
		}
	}
}

func TestAutoNumberIsNotReusedAfterDelete(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	autoNumber := h.addField(tenant, user, tableID, data.FieldInput{Name: "编号", Type: fieldtype.AutoNumber})

	first := h.mustCreate(tableID, map[string]any{}, tenant, user)
	second := h.mustCreate(tableID, map[string]any{}, tenant, user)
	if first.obj("data")[autoNumber.ID] != float64(1) {
		t.Fatalf("first auto number = %v", first.obj("data")[autoNumber.ID])
	}
	if second.obj("data")[autoNumber.ID] != float64(2) {
		t.Fatalf("second auto number = %v", second.obj("data")[autoNumber.ID])
	}
	if res := h.delete("/v1/tables/"+tableID+"/records/"+first.str("id"), tenant, user); res.status != http.StatusNoContent {
		t.Fatalf("delete status = %d body %s", res.status, res.raw)
	}
	third := h.mustCreate(tableID, map[string]any{}, tenant, user)
	if third.obj("data")[autoNumber.ID] != float64(3) {
		t.Fatalf("auto number after delete = %v, want 3 (never reused)", third.obj("data")[autoNumber.ID])
	}
}

func TestUniqueValueConflict(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	unique := h.addField(tenant, user, tableID, data.FieldInput{
		Name: "唯一", Type: fieldtype.Text, Unique: true,
	})
	if res := h.createRecord(tableID, map[string]any{unique.ID: "dup"}, tenant, user); res.status != http.StatusCreated {
		t.Fatalf("first status = %d body %s", res.status, res.raw)
	}
	res := h.createRecord(tableID, map[string]any{unique.ID: "dup"}, tenant, user)
	if res.status != http.StatusConflict || res.code() != "validation.duplicate_value" {
		t.Fatalf("status=%d code=%q body %s", res.status, res.code(), res.raw)
	}
	if res.details()["field"] != unique.ID {
		t.Fatalf("details.field = %v", res.details()["field"])
	}
	// Empty values never participate in the unique constraint.
	for i := 0; i < 2; i++ {
		if res := h.createRecord(tableID, map[string]any{}, tenant, user); res.status != http.StatusCreated {
			t.Fatalf("empty value %d status = %d body %s", i, res.status, res.raw)
		}
	}
}
