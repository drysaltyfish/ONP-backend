// The M2 milestone acceptance run, part 1: the table fixture every step builds on and
// the two presentation steps of spec §9.1 (five view types, independent view filters and
// an aggregate-consistent group summary). Each case starts from an empty database and
// acts over HTTP with a real session token (see m2_harness_test.go).
package app_test

import (
	"net/http"
	"sort"
	"testing"
)

// m2Table is the demonstration table of steps one and two: the field families
// the five view types need (text, single select, start and end date, number) plus
// the relation field a later step adds.
type m2Table struct {
	appID   string
	tableID string
	// fields maps a field name to its id.
	fields map[string]string

	title, stage, start, end, amount string
}

// newM2Table creates the demonstration application and table through the API.
func (r *m2Run) newM2Table() *m2Table {
	r.t.Helper()
	app := r.owner.do(http.MethodPost, "/v1/apps", map[string]any{"name": "M2 验收应用"}).must(http.StatusCreated)
	table := r.owner.do(http.MethodPost, "/v1/apps/"+app.id()+"/tables", map[string]any{
		"name": "任务",
		"fields": []map[string]any{
			{"name": "阶段", "type": "single_select", "options": []map[string]any{
				{"id": "opt-todo", "name": "待办"},
				{"id": "opt-doing", "name": "进行中"},
				{"id": "opt-done", "name": "已完成"},
			}},
			{"name": "开始日期", "type": "date"},
			{"name": "结束日期", "type": "date"},
			{"name": "工作量", "type": "number"},
		},
	}).must(http.StatusCreated)
	out := &m2Table{appID: app.id(), tableID: table.id(), fields: map[string]string{}}
	for _, field := range r.owner.do(http.MethodGet, "/v1/tables/"+out.tableID+"/fields", nil).must(http.StatusOK).items() {
		name, _ := field["name"].(string)
		id, _ := field["id"].(string)
		out.fields[name] = id
		if primary, _ := field["is_primary"].(bool); primary {
			out.title = id
		}
	}
	for name, target := range map[string]*string{
		"阶段": &out.stage, "开始日期": &out.start, "结束日期": &out.end, "工作量": &out.amount,
	} {
		if out.fields[name] == "" {
			r.t.Fatalf("the created table has no field %q: %v", name, out.fields)
		}
		*target = out.fields[name]
	}
	if out.title == "" {
		r.t.Fatalf("the created table has no primary field: %v", out.fields)
	}
	return out
}

// record creates one record and returns its decoded body.
func (r *m2Run) record(tableID string, values map[string]any) map[string]any {
	r.t.Helper()
	created := r.owner.do(http.MethodPost, "/v1/tables/"+tableID+"/records", map[string]any{"data": values}).must(http.StatusCreated)
	return created.body
}

// createView creates one view and returns its decoded body.
func (r *m2Run) createView(tableID string, body map[string]any) map[string]any {
	r.t.Helper()
	return r.owner.do(http.MethodPost, "/v1/tables/"+tableID+"/views", body).must(http.StatusCreated).body
}

// viewRecords reads one view and returns the decoded envelope (items, groups,
// total, warnings).
func (r *m2Run) viewRecords(viewID string) m2Response {
	r.t.Helper()
	return r.owner.do(http.MethodGet, "/v1/views/"+viewID+"/records", nil).must(http.StatusOK)
}

// TestM2Step1FiveViewTypes is step one of spec §9.1: one table, five views, and
// each view type is accepted with its own configuration section. The type only
// selects the configuration rules; the read stays one endpoint, which is why the
// grid view keeps its default and the other four are stored beside it.
func TestM2Step1FiveViewTypes(t *testing.T) {
	run := newM2Run(t)
	table := run.newM2Table()

	// The table is created with its own grid view, so the five types are one
	// default plus four created ones.
	views := run.owner.do(http.MethodGet, "/v1/tables/"+table.tableID+"/views", nil).must(http.StatusOK).items()
	if len(views) != 1 {
		t.Fatalf("a new table has %d views, want the default grid view: %v", len(views), views)
	}
	if got := m2String(t, views[0], "type"); got != "grid" {
		t.Fatalf("default view type = %q, want grid", got)
	}

	kanban := run.createView(table.tableID, map[string]any{
		"name": "看板", "type": "kanban",
		"config": map[string]any{"group": []string{table.stage}},
	})
	if got := m2String(t, kanban, "type"); got != "kanban" {
		t.Fatalf("kanban view type = %q", got)
	}
	calendar := run.createView(table.tableID, map[string]any{
		"name": "日历", "type": "calendar",
		"config": map[string]any{"date_field": table.start},
	})
	if got := m2String(t, calendar, "type"); got != "calendar" {
		t.Fatalf("calendar view type = %q", got)
	}
	gantt := run.createView(table.tableID, map[string]any{
		"name": "甘特", "type": "gantt",
		"config": map[string]any{"start_field": table.start, "end_field": table.end},
	})
	if got := m2String(t, gantt, "type"); got != "gantt" {
		t.Fatalf("gantt view type = %q", got)
	}
	form := run.createView(table.tableID, map[string]any{
		"name": "表单", "type": "form",
		"config": map[string]any{"form": map[string]any{
			"title": "任务登记",
			"fields": []map[string]any{
				{"field_id": table.title, "required": true, "hint": "一句话说明任务"},
				{"field_id": table.stage},
			},
		}},
	})
	if got := m2String(t, form, "type"); got != "form" {
		t.Fatalf("form view type = %q", got)
	}

	// The five types are the documented whitelist; a sixth is refused with the
	// error code the contract kept for unknown types.
	res := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/views", map[string]any{
		"name": "画册", "type": "gallery",
	})
	if code := res.mustFail(http.StatusUnprocessableEntity); code != "validation.view_type_unsupported" {
		t.Fatalf("creating a gallery view = %q, want validation.view_type_unsupported", code)
	}

	// Kanban requires exactly one single select group dimension: an invalid
	// configuration is refused at save time, naming the section.
	bad := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/views", map[string]any{
		"name": "坏看板", "type": "kanban",
		"config": map[string]any{"group": []string{table.amount}},
	})
	if code := bad.mustFail(http.StatusUnprocessableEntity); code != "validation.invalid" {
		t.Fatalf("grouping a kanban view by a number = %q, want validation.invalid", code)
	}

	listed := run.owner.do(http.MethodGet, "/v1/tables/"+table.tableID+"/views", nil).must(http.StatusOK).items()
	types := make([]string, 0, len(listed))
	for _, view := range listed {
		types = append(types, m2String(t, view, "type"))
	}
	sort.Strings(types)
	if want := []string{"calendar", "form", "gantt", "grid", "kanban"}; len(types) != len(want) {
		t.Fatalf("view types = %v, want %v", types, want)
	} else {
		for i := range want {
			if types[i] != want[i] {
				t.Fatalf("view types = %v, want %v", types, want)
			}
		}
	}
}

// m2RecordIDs sorts the ids of one item list, which is how a case compares two
// reads without depending on their order.
func m2RecordIDs(t *testing.T, items []map[string]any) []string {
	t.Helper()
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, m2String(t, item, "id"))
	}
	sort.Strings(out)
	return out
}

// m2Equal compares two sorted string slices.
func m2Equal(want, got []string) bool {
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if want[i] != got[i] {
			return false
		}
	}
	return true
}

// m2SeedTasks writes the four demonstration records steps two and eight read:
// two of them share the 待办 stage, two carry a workload above twenty-five.
func (r *m2Run) seedTasks(table *m2Table) map[string]string {
	r.t.Helper()
	rows := []struct {
		name, stage string
		start, end  string
		amount      string
	}{
		{"任务A", "opt-todo", "2025-01-01", "2025-01-05", "10"},
		{"任务B", "opt-doing", "2025-01-06", "2025-01-10", "20"},
		{"任务C", "opt-done", "2025-01-11", "2025-01-15", "30"},
		{"任务D", "opt-todo", "2025-01-16", "2025-01-20", "40"},
	}
	ids := make(map[string]string, len(rows))
	for _, row := range rows {
		created := r.record(table.tableID, map[string]any{
			table.title: row.name, table.stage: row.stage,
			table.start: row.start, table.end: row.end, table.amount: row.amount,
		})
		ids[row.name] = m2String(r.t, created, "id")
	}
	return ids
}

// TestM2Step2ViewsFilterIndependentlyAndGroupLikeTheAggregate is step two of
// spec §9.1: two views of the same table carry different filters and neither
// read affects the other, and a grouped view summarizes its rows with the same
// numbers the aggregate reports for the same dimensions.
func TestM2Step2ViewsFilterIndependentlyAndGroupLikeTheAggregate(t *testing.T) {
	run := newM2Run(t)
	table := run.newM2Table()
	ids := run.seedTasks(table)

	pending := run.createView(table.tableID, map[string]any{
		"name": "待办", "type": "grid",
		"config": map[string]any{"filter": map[string]any{"and": []map[string]any{
			{"field": table.stage, "op": "eq", "value": "opt-todo"},
		}}},
	})
	busy := run.createView(table.tableID, map[string]any{
		"name": "高工作量", "type": "grid",
		"config": map[string]any{"filter": map[string]any{"and": []map[string]any{
			{"field": table.amount, "op": "gt", "value": 25},
		}}},
	})

	wantPending := []string{ids["任务A"], ids["任务D"]}
	sort.Strings(wantPending)
	wantBusy := []string{ids["任务C"], ids["任务D"]}
	sort.Strings(wantBusy)

	// Two reads of the same view, with a read of the other view in between: a
	// view filter is stored configuration, not a query parameter, so one read
	// cannot leak into the next.
	first := run.viewRecords(m2String(t, pending, "id"))
	if got := m2RecordIDs(t, first.items()); !m2Equal(wantPending, got) {
		t.Fatalf("the 待办 view returned %v, want %v: %s", got, wantPending, first.raw)
	}
	if got := first.number("total"); got != 2 {
		t.Fatalf("the 待办 view reports total=%v, want 2", got)
	}
	second := run.viewRecords(m2String(t, busy, "id"))
	if got := m2RecordIDs(t, second.items()); !m2Equal(wantBusy, got) {
		t.Fatalf("the 高工作量 view returned %v, want %v: %s", got, wantBusy, second.raw)
	}
	again := run.viewRecords(m2String(t, pending, "id"))
	if got := m2RecordIDs(t, again.items()); !m2Equal(wantPending, got) {
		t.Fatalf("the 待办 view returned %v on the second read, want %v: %s", got, wantPending, again.raw)
	}

	// The grouped view counts the same rows the aggregate counts for the same
	// dimension.
	grouped := run.createView(table.tableID, map[string]any{
		"name": "按阶段分组", "type": "kanban",
		"config": map[string]any{"group": []string{table.stage}},
	})
	groupedID := m2String(t, grouped, "id")
	read := run.viewRecords(groupedID)
	groups := read.objects("groups")
	if len(groups) != 3 {
		t.Fatalf("the grouped view returned %d groups, want 3: %s", len(groups), read.raw)
	}
	groupCounts := make(map[string]float64, len(groups))
	for _, group := range groups {
		value, _ := group["value"].(string)
		groupCounts[value] = m2Float(t, group, "count")
	}
	for value, want := range map[string]float64{"opt-todo": 2, "opt-doing": 1, "opt-done": 1} {
		if got := groupCounts[value]; got != want {
			t.Fatalf("group %s carries %v rows, want %v: %s", value, got, want, read.raw)
		}
	}
	if total := read.number("total"); total != 4 {
		t.Fatalf("the grouped view reports total=%v, want 4", total)
	}

	aggregate := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/records:aggregate", map[string]any{
		"group_by": []string{table.stage},
		"metrics":  []map[string]any{{"fn": "count"}},
	}).must(http.StatusOK)
	buckets := aggregate.objects("buckets")
	if len(buckets) != len(groups) {
		t.Fatalf("the aggregate returned %d buckets, the view %d groups: %s", len(buckets), len(groups), aggregate.raw)
	}
	for _, bucket := range buckets {
		key := m2Object(t, bucket, "key")
		value, _ := key[table.stage].(string)
		metrics := m2Object(t, bucket, "metrics")
		if got := m2Float(t, metrics, "count"); got != groupCounts[value] {
			t.Fatalf("the aggregate counts %v rows in %s, the view %v: %s", got, value, groupCounts[value], aggregate.raw)
		}
	}

	// A grouped read is an offset page: a cursor would have no stable row order
	// to walk, so the contract refuses it instead of answering differently.
	res := run.owner.do(http.MethodGet, "/v1/views/"+groupedID+"/records?cursor=v1.invalid", nil)
	if code := res.mustFail(http.StatusUnprocessableEntity); code != "pagination.cursor_unsupported" {
		t.Fatalf("a grouped read with a cursor = %q, want pagination.cursor_unsupported", code)
	}
}
