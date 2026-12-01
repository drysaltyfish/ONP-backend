package io_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/bitnp/onp-backend/internal/views"
)

// TestExportByViewWritesVisibleColumnsAndFilteredRows is the view source: the
// CSV header is the view's visible fields, the rows are the view's filtered
// records and a hidden field never reaches the file.
func TestExportByViewWritesVisibleColumnsAndFilteredRows(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table(
		testutil.FieldSpec{Name: "状态", Type: fieldtype.SingleSelect,
			Options: []fieldtype.Option{{Name: "进行中"}, {Name: "完成"}}},
		testutil.FieldSpec{Name: "金额", Type: fieldtype.Number, Property: map[string]any{"precision": 2}},
		testutil.FieldSpec{Name: "密级", Type: fieldtype.Text},
	)
	fields := h.fields(table.TableID())
	doing := fields["状态"].Options[0].ID
	finishedState := fields["状态"].Options[1].ID
	table.Record(map[string]any{"标题": "甲", "状态": doing, "金额": "12.50", "密级": "内部"})
	table.Record(map[string]any{"标题": "乙", "状态": doing, "金额": "0.5", "密级": "公开"})
	table.Record(map[string]any{"标题": "丙", "状态": finishedState, "金额": "99", "密级": "内部"})

	view := table.View(testutil.ViewOpt{
		Filter: map[string]any{"field": "状态", "op": "eq", "value": doing},
		Fields: []views.FieldSetting{{Field: "密级", Hidden: true}},
	})

	job := h.submit(table.TableID(), map[string]any{"format": "csv", "view_id": view.ID})
	finished := h.wait(job.ID)
	if finished.Status != "succeeded" {
		t.Fatalf("export status = %s error=%+v, want succeeded", finished.Status, finished.Error)
	}
	rows := h.downloadCSV(finished)
	if len(rows) != 3 {
		t.Fatalf("csv has %d rows (header + records), want 3: %v", len(rows), rows)
	}
	header := rows[0]
	for _, name := range []string{"标题", "状态", "金额"} {
		columnIndex(t, header, name)
	}
	for _, cell := range header {
		if cell == "密级" {
			t.Fatalf("csv header %v contains the hidden field %q", header, cell)
		}
	}

	// The rows are the view's filtered records, keyed by their primary value.
	title := columnIndex(t, header, "标题")
	state := columnIndex(t, header, "状态")
	amount := columnIndex(t, header, "金额")
	byTitle := map[string][]string{}
	for _, row := range rows[1:] {
		byTitle[row[title]] = row
	}
	if len(byTitle) != 2 || byTitle["甲"] == nil || byTitle["乙"] == nil {
		t.Fatalf("exported titles = %v, want 甲 and 乙", sortedNames2(byTitle))
	}
	if _, filtered := byTitle["丙"]; filtered {
		t.Fatalf("the view filter did not exclude 丙: %v", byTitle)
	}
	// Stored values leave the service unchanged: the option id, the canonical
	// decimal of the number cell.
	if got := byTitle["甲"][state]; got != doing {
		t.Errorf("状态 cell = %q, want the stored option id %q", got, doing)
	}
	if got := byTitle["甲"][amount]; got != "12.5" {
		t.Errorf("金额 cell = %q, want the canonical decimal 12.5", got)
	}
}

// TestExportByFilterHonoursRowPredicateAndKeepsStoredValues is the filter
// source seen by a restricted member: the stored row predicate decides which
// rows exist for that caller, a link cell is exported as its target id and the
// JSON object keys are field ids.
func TestExportByFilterHonoursRowPredicateAndKeepsStoredValues(t *testing.T) {
	h := newHarness(t)
	app := h.tenant.App()
	target := app.Table()
	targetRecord := target.Record(map[string]any{"标题": "目标记录"})

	source := app.Table(
		testutil.FieldSpec{Name: "密级", Type: fieldtype.Text},
		testutil.FieldSpec{Name: "关联", Type: fieldtype.Link,
			Property: map[string]any{"target_table_id": target.TableID()}},
	)
	fields := h.fields(source.TableID())
	source.Record(map[string]any{"标题": "公开A", "密级": "公开", "关联": targetRecord.RecordID})
	source.Record(map[string]any{"标题": "公开B", "密级": "公开"})
	source.Record(map[string]any{"标题": "内部C", "密级": "内部"})

	member := h.restrictedMember(app.AppID, source.TableID(), fields["密级"].ID, "公开")

	// No filter: every row the caller may see, and nothing else.
	job := h.submitAs(member, source.TableID(), map[string]any{"format": "json"})
	finished := h.wait(job.ID)
	if finished.Status != "succeeded" {
		t.Fatalf("export status = %s error=%+v, want succeeded", finished.Status, finished.Error)
	}
	exported := h.downloadJSON(finished)
	if len(exported) != 2 {
		t.Fatalf("exported %d records, want the 2 rows inside the row predicate: %v", len(exported), exported)
	}
	titles := map[string]bool{}
	for _, item := range exported {
		titles[item[fields["标题"].ID].(string)] = true
	}
	if titles["内部C"] {
		t.Fatalf("a row outside the caller's row predicate was exported: %v", sortedNames(titles))
	}
	// The link cell keeps the stored target id instead of the read summary.
	var linked map[string]any
	for _, item := range exported {
		if item[fields["关联"].ID] != nil {
			linked = item
		}
	}
	if linked == nil {
		t.Fatalf("no exported record carries the link cell: %v", exported)
	}
	if got := linked[fields["关联"].ID]; got != targetRecord.RecordID {
		t.Errorf("link cell = %#v, want the stored target id %q", got, targetRecord.RecordID)
	}

	// With a filter: the filter narrows further, it never widens the predicate.
	job = h.submitAs(member, source.TableID(), map[string]any{
		"format": "json",
		"filter": map[string]any{"field": fields["标题"].ID, "op": "contains", "value": "公开B"},
	})
	finished = h.wait(job.ID)
	filtered := h.downloadJSON(finished)
	if len(filtered) != 1 || filtered[0][fields["标题"].ID] != "公开B" {
		t.Fatalf("filtered export = %v, want the single 公开B record", filtered)
	}
}

// TestExportRequestIsValidatedBeforeTheJobExists locks the submit-time
// validation: an unsupported format, two sources or an unreadable field is
// refused without creating a job, so a bad request never shows up in the task
// list.
func TestExportRequestIsValidatedBeforeTheJobExists(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table(testutil.FieldSpec{Name: "备注", Type: fieldtype.Text})
	view := table.View()

	cases := []struct {
		name   string
		body   map[string]any
		status int
		code   string
	}{
		{
			// xlsx became a real format in ticket 16, so the placeholder that
			// proved an unsupported format is refused uses one that stays
			// unsupported.
			name:   "unsupported format",
			body:   map[string]any{"format": "pdf"},
			status: http.StatusUnprocessableEntity,
			code:   "validation.invalid",
		},
		{
			name:   "missing format",
			body:   map[string]any{},
			status: http.StatusUnprocessableEntity,
			code:   "validation.invalid",
		},
		{
			name: "view and filter together",
			body: map[string]any{"format": "csv", "view_id": view.ID,
				"filter": map[string]any{"field": "01HX00000000000000000000A1", "op": "eq", "value": "x"}},
			status: http.StatusUnprocessableEntity,
			code:   "validation.invalid",
		},
		{
			name:   "unknown field selection",
			body:   map[string]any{"format": "csv", "fields": []string{"01HX00000000000000000000A2"}},
			status: http.StatusForbidden,
			code:   "field.forbidden",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := h.do(http.MethodPost, "/v1/tables/"+table.TableID()+"/exports", c.body)
			if res.StatusCode != c.status {
				t.Fatalf("status = %d, want %d: %s", res.StatusCode, c.status, readAll(t, res))
			}
			if got := decodeError(t, res).Error.Code; got != c.code {
				t.Fatalf("error code = %q, want %q", got, c.code)
			}
		})
	}

	listed := h.list(table.TableID(), "limit=10")
	if listed.Total != 0 || len(listed.Items) != 0 {
		t.Fatalf("refused requests created jobs: %+v", listed)
	}

	// A filter the compiler refuses is refused at submit time as well, so the
	// job never exists.
	res := h.do(http.MethodPost, "/v1/tables/"+table.TableID()+"/exports", map[string]any{
		"format": "csv",
		"filter": map[string]any{"field": "01HX00000000000000000000A3", "op": "eq", "value": "x"},
	})
	if res.StatusCode != http.StatusForbidden && res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("unknown filter field = %d %s, want a 4xx refusal", res.StatusCode, readAll(t, res))
	}
}

// TestExportTaskListPagesTheTablesExports covers the offset-paged task list of
// one table: newest first, total counted, and another tenant cannot read it.
func TestExportTaskListPagesTheTablesExports(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table(testutil.FieldSpec{Name: "备注", Type: fieldtype.Text})
	var ids []string
	for i := 0; i < 3; i++ {
		job := h.submit(table.TableID(), map[string]any{"format": "csv"})
		ids = append(ids, job.ID)
		h.wait(job.ID)
	}

	first := h.list(table.TableID(), "limit=2&offset=0")
	if first.Total != 3 {
		t.Fatalf("total = %d, want 3", first.Total)
	}
	if len(first.Items) != 2 {
		t.Fatalf("first page has %d items, want 2", len(first.Items))
	}
	if first.Items[0].ID != ids[2] || first.Items[1].ID != ids[1] {
		t.Fatalf("first page = %v, want the two newest exports %v", idsOf(first.Items), ids[1:])
	}
	second := h.list(table.TableID(), "limit=2&offset=2")
	if len(second.Items) != 1 || second.Items[0].ID != ids[0] {
		t.Fatalf("second page = %v, want the oldest export %q", idsOf(second.Items), ids[0])
	}

	other := h.stack.Seed().NewTenant()
	res := h.doAs(other.TenantID, other.UserID, http.MethodGet, "/v1/tables/"+table.TableID()+"/exports", nil)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("cross tenant task list = %d, want 404: %s", res.StatusCode, readAll(t, res))
	}
	res = h.doAs(other.TenantID, other.UserID, http.MethodPost, "/v1/tables/"+table.TableID()+"/exports",
		map[string]any{"format": "csv"})
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("cross tenant export = %d, want 404: %s", res.StatusCode, readAll(t, res))
	}
}

// TestExpiredExportArtifactAnswers410 covers the retention window: after seven
// days the download is gone (410) while the export task stays readable and
// stops advertising a download.
func TestExpiredExportArtifactAnswers410(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table(testutil.FieldSpec{Name: "备注", Type: fieldtype.Text})
	table.Record(map[string]any{"标题": "保留窗口"})

	job := h.submit(table.TableID(), map[string]any{"format": "csv"})
	finished := h.wait(job.ID)
	if finished.Status != "succeeded" || finished.DownloadURL == "" {
		t.Fatalf("export = %+v, want a downloadable success", finished)
	}
	if code, body := h.download(finished.DownloadURL); code != http.StatusOK || len(body) == 0 {
		t.Fatalf("download = %d %q, want 200 with content", code, body)
	}

	h.clk.Advance(8 * 24 * time.Hour)
	if _, err := h.stack.Runtime.Jobs.Expire(h.ctx()); err != nil {
		t.Fatalf("expire sweep: %v", err)
	}

	code, body := h.download(finished.DownloadURL)
	if code != http.StatusGone {
		t.Fatalf("expired download = %d %s, want 410", code, body)
	}
	res := h.do(http.MethodGet, "/v1/exports/"+job.ID, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("expired export status = %d, want 200", res.StatusCode)
	}
	var after exportStatus
	decodeJSON(t, res, &after)
	if after.DownloadURL != "" {
		t.Fatalf("expired export still advertises %q", after.DownloadURL)
	}
}

// TestExportTaskIsScopedToExports keeps /v1/exports/{id} from becoming a
// generic job read: an unknown or foreign id is the job 404.
func TestExportTaskIsScopedToExports(t *testing.T) {
	h := newHarness(t)
	res := h.do(http.MethodGet, "/v1/exports/01HX0000000000000000000001", nil)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown export = %d, want 404: %s", res.StatusCode, readAll(t, res))
	}
	if got := decodeError(t, res).Error.Code; got != "job.not_found" {
		t.Fatalf("error code = %q, want job.not_found", got)
	}
}

// TestExportOmitsFieldsTheCallerCannotRead is the permission half of the column
// rule: a field the caller may not read never becomes a column, so an export
// cannot be used as a field-level back door.
func TestExportOmitsFieldsTheCallerCannotRead(t *testing.T) {
	h := newHarness(t)
	app := h.tenant.App()
	table := app.Table(
		testutil.FieldSpec{Name: "公开", Type: fieldtype.Text},
		testutil.FieldSpec{Name: "密级", Type: fieldtype.Text},
	)
	fields := h.fields(table.TableID())
	table.Record(map[string]any{"标题": "记录", "公开": "可见", "密级": "内部"})

	member := h.fieldRestrictedMember(app.AppID, table.TableID(), fields["密级"].ID)
	job := h.submitAs(member, table.TableID(), map[string]any{"format": "csv"})
	finished := h.wait(job.ID)
	if finished.Status != "succeeded" {
		t.Fatalf("export status = %s error=%+v, want succeeded", finished.Status, finished.Error)
	}
	rows := h.downloadCSV(finished)
	for _, cell := range rows[0] {
		if cell == "密级" {
			t.Fatalf("csv header %v contains the unreadable field", rows[0])
		}
	}
	open := columnIndex(t, rows[0], "公开")
	if len(rows) != 2 || rows[1][open] != "可见" {
		t.Fatalf("csv rows = %v, want the single visible record", rows)
	}
}

// TestExportArtifactDownloadIsTenantScoped keeps the produced file inside the
// tenant: the artifact endpoint is the only download surface and it answers 404
// for another tenant even with a valid id.
func TestExportArtifactDownloadIsTenantScoped(t *testing.T) {
	h := newHarness(t)
	table := h.tenant.App().Table(testutil.FieldSpec{Name: "备注", Type: fieldtype.Text})
	table.Record(map[string]any{"标题": "本租户"})
	job := h.submit(table.TableID(), map[string]any{"format": "csv"})
	finished := h.wait(job.ID)
	if finished.DownloadURL == "" {
		t.Fatalf("export produced no artifact: %+v", finished)
	}
	other := h.stack.Seed().NewTenant()
	res := h.doAs(other.TenantID, other.UserID, http.MethodGet, finished.DownloadURL, nil)
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("cross tenant download = %d, want 404: %s", res.StatusCode, readAll(t, res))
	}
	if code, body := h.download(finished.DownloadURL); code != http.StatusOK || len(body) == 0 {
		t.Fatalf("owner download = %d %q, want 200 with content", code, body)
	}
}

// --- helpers ---

// restrictedMember creates a tenant member whose only read access to the table
// is a table-level role carrying the given row predicate.
func (h *harness) restrictedMember(appID, tableID, fieldID, value string) *testutil.TenantRef {
	h.t.Helper()
	predicate := fmt.Sprintf("{\"field\":%q,\"op\":\"eq\",\"value\":%q}", fieldID, value)
	return h.scopedMember(appID, tableID, fieldID[len(fieldID)-6:], predicate, "")
}

// fieldRestrictedMember creates a member whose role hides one field: the field
// is not unreadable because of the view mask, but because of the permission
// description, which is what the export must trim too.
func (h *harness) fieldRestrictedMember(appID, tableID, fieldID string) *testutil.TenantRef {
	h.t.Helper()
	perms := fmt.Sprintf("{%q:{\"read\":false,\"write\":false}}", fieldID)
	return h.scopedMember(appID, tableID, "field-"+fieldID[len(fieldID)-6:], "", perms)
}

// scopedMember creates a tenant member bound to a table-level role carrying the
// given row predicate and field permissions (both raw JSON, empty for none).
func (h *harness) scopedMember(appID, tableID, suffix, predicate, fieldPerms string) *testutil.TenantRef {
	h.t.Helper()
	actor := identity.Actor{
		UserID: h.tenant.UserID, TenantID: h.tenant.TenantID,
		Scopes: []string{identity.ScopeTenantAdmin},
	}
	user, err := h.stack.Runtime.Identity.CreateUser(h.ctx(), actor, identity.CreateUserRequest{
		Username: "member-" + suffix,
		Email:    "member-" + suffix + "@example.test",
		Password: testutil.DefaultPassword,
	})
	if err != nil {
		h.t.Fatalf("create member: %v", err)
	}
	role, err := h.stack.Runtime.Policy.CreateRole(h.ctx(), appID, policy.RoleInput{
		Name:         "受限读者 " + suffix,
		Permissions:  map[string][]string{"table": {"read"}, "record": {"read"}},
		RowPredicate: rawJSON(predicate),
		FieldPerms:   rawJSON(fieldPerms),
	})
	if err != nil {
		h.t.Fatalf("create restricted role: %v", err)
	}
	if _, err := h.stack.Runtime.Policy.CreateBinding(h.ctx(), appID, policy.RoleBinding{
		RoleID: role.ID, PrincipalType: policy.PrincipalUser, PrincipalID: user.ID,
		ResourceType: policy.BindTable, ResourceID: tableID,
	}); err != nil {
		h.t.Fatalf("bind restricted role: %v", err)
	}
	return &testutil.TenantRef{TenantID: h.tenant.TenantID, UserID: user.ID}
}

// rawJSON returns the raw value of a fixture, or nil for "no override".
func rawJSON(value string) json.RawMessage {
	if value == "" {
		return nil
	}
	return json.RawMessage(value)
}

// submitAs submits an export as an explicit principal.
func (h *harness) submitAs(who *testutil.TenantRef, tableID string, body map[string]any) exportStatus {
	h.t.Helper()
	res := h.doAs(who.TenantID, who.UserID, http.MethodPost, "/v1/tables/"+tableID+"/exports", body)
	if res.StatusCode != http.StatusAccepted {
		h.t.Fatalf("submit export as %s = %d %s, want 202", who.UserID, res.StatusCode, readAll(h.t, res))
	}
	var job exportStatus
	decodeJSON(h.t, res, &job)
	return job
}

// downloadJSON fetches the artifact of a finished export and decodes it as the
// array of field-keyed objects the JSON format produces.
func (h *harness) downloadJSON(status exportStatus) []map[string]any {
	h.t.Helper()
	if status.DownloadURL == "" {
		h.t.Fatalf("export %s reported no download url: %+v", status.ID, status)
	}
	code, body := h.download(status.DownloadURL)
	if code != http.StatusOK {
		h.t.Fatalf("download %s = %d %s", status.DownloadURL, code, body)
	}
	var out []map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		h.t.Fatalf("decode json export (%s): %v", body, err)
	}
	return out
}

// taskPage is the decoded task list body.
type taskPage struct {
	Items []exportStatus `json:"items"`
	Total int            `json:"total"`
}

func (h *harness) list(tableID, query string) taskPage {
	h.t.Helper()
	res := h.do(http.MethodGet, "/v1/tables/"+tableID+"/exports?"+query, nil)
	if res.StatusCode != http.StatusOK {
		h.t.Fatalf("list exports = %d %s, want 200", res.StatusCode, readAll(h.t, res))
	}
	var page taskPage
	decodeJSON(h.t, res, &page)
	return page
}

func idsOf(items []exportStatus) []string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = item.ID
	}
	return out
}

// sortedNames renders a name set in a deterministic order for assertions.
func sortedNames(values map[string]bool) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

// sortedNames2 renders the keys of a title-keyed row map.
func sortedNames2[T any](values map[string]T) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
