package views_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// groupFixture is one table with the field families a grouped view can use: a
// single select and a multi select to group by, a checkbox, a date, a number to
// filter and sort on and a text column.
type groupFixture struct {
	stage  string
	tags   string
	day    string
	amount string
	done   string
	note   string
}

func newGroupFixture(h *harness, tenant, owner, tableID string) groupFixture {
	h.t.Helper()
	options := []fieldtype.Option{{ID: "opt-a", Name: "A"}, {ID: "opt-b", Name: "B"}}
	return groupFixture{
		stage: h.addField(tenant, owner, tableID, data.FieldInput{
			Name: "stage", Type: fieldtype.SingleSelect, Options: options,
		}).ID,
		tags: h.addField(tenant, owner, tableID, data.FieldInput{
			Name: "tags", Type: fieldtype.MultiSelect,
			Options: []fieldtype.Option{{ID: "tag-x", Name: "X"}, {ID: "tag-y", Name: "Y"}},
		}).ID,
		day:    h.addField(tenant, owner, tableID, data.FieldInput{Name: "day", Type: fieldtype.Date}).ID,
		amount: h.addField(tenant, owner, tableID, data.FieldInput{Name: "amount", Type: fieldtype.Number}).ID,
		done:   h.addField(tenant, owner, tableID, data.FieldInput{Name: "done", Type: fieldtype.Checkbox}).ID,
		note:   h.addField(tenant, owner, tableID, data.FieldInput{Name: "note", Type: fieldtype.Text}).ID,
	}
}

// seed writes the three rows the grouped cases group and order.
func (f groupFixture) seed(h *harness, tenant, owner, tableID, primary string) {
	h.t.Helper()
	h.createRecord(tableID, tenant, owner, map[string]any{
		primary: "one", f.stage: "opt-a", f.tags: []any{"tag-x"}, f.day: "2025-01-01",
		f.amount: "10", f.done: true, f.note: "first",
	})
	h.createRecord(tableID, tenant, owner, map[string]any{
		primary: "two", f.stage: "opt-b", f.tags: []any{"tag-x", "tag-y"}, f.day: "2025-01-02",
		f.amount: "20", f.done: false, f.note: "second",
	})
	h.createRecord(tableID, tenant, owner, map[string]any{
		primary: "three", f.stage: "opt-a", f.tags: []any{"tag-y"}, f.day: "2025-01-03",
		f.amount: "30", f.done: true, f.note: "third",
	})
}

// aggregate posts one aggregate request, the reference the group summary of a
// view must match.
func (h *harness) aggregate(tableID, tenant, user string, body map[string]any) apiResponse {
	return h.do(request{method: http.MethodPost, path: "/v1/tables/" + tableID + "/records:aggregate",
		body: body, tenant: tenant, user: user})
}

// groups returns the group summary of a view read.
func (r apiResponse) groups() []any {
	value, _ := r.body["groups"].([]any)
	return value
}

// groupCounts maps the outer group value of a summary to its count, as the
// canonical JSON of the value so an array key is comparable.
func groupCounts(t *testing.T, res apiResponse) map[string]float64 {
	t.Helper()
	out := make(map[string]float64, len(res.groups()))
	for _, entry := range res.groups() {
		group, _ := entry.(map[string]any)
		out[canonicalJSON(t, group["value"])] = number(t, group["count"])
	}
	return out
}

// canonicalJSON renders one decoded JSON value back to a comparable string.
func canonicalJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %v: %v", value, err)
	}
	return string(raw)
}

// number reads one JSON number of a response body.
func number(t *testing.T, value any) float64 {
	t.Helper()
	switch typed := value.(type) {
	case float64:
		return typed
	case json.Number:
		out, err := typed.Float64()
		if err != nil {
			t.Fatalf("number %v: %v", value, err)
		}
		return out
	default:
		t.Fatalf("value %v is not a number", value)
		return 0
	}
}

// firstAppearance returns the distinct group keys of the page in the order they
// first appear, as canonical JSON of the dimension tuple.
func firstAppearance(t *testing.T, items []any, dimensions []string) []string {
	t.Helper()
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		record, _ := item.(map[string]any)
		cell := dataOf(record)
		key := make([]any, 0, len(dimensions))
		for _, dimension := range dimensions {
			key = append(key, cell[dimension])
		}
		canonical := canonicalJSON(t, key)
		if _, done := seen[canonical]; done {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	return out
}

// summaryOrder returns the group keys of a summary in the order the response
// lists them.
func summaryOrder(t *testing.T, res apiResponse, dimensions []string) []string {
	t.Helper()
	out := make([]string, 0, len(res.groups()))
	for _, entry := range res.groups() {
		group, _ := entry.(map[string]any)
		key := make([]any, 0, len(dimensions))
		for _, dimension := range dimensions {
			if value, present := group["key"].(map[string]any); present && len(dimensions) > 1 {
				key = append(key, value[dimension])
				continue
			}
			key = append(key, group["value"])
		}
		out = append(out, canonicalJSON(t, key))
	}
	return out
}

// TestGroupedViewSummaryMatchesTheAggregate is the correctness anchor of the
// grouped read (D2.3): the group summary of a view counts exactly the rows the
// page returns, and the same filter through the aggregate endpoint produces the
// same numbers.
func TestGroupedViewSummaryMatchesTheAggregate(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	f := newGroupFixture(h, tenant, owner, tableID)
	f.seed(h, tenant, owner, tableID, primary.ID)

	view := h.createView(tableID, tenant, owner, map[string]any{
		"name": "按阶段", "type": "grid",
		"config": map[string]any{"group": []any{f.stage}},
	})
	if view.status != http.StatusCreated {
		t.Fatalf("create grouped view: %d %s", view.status, view.raw)
	}
	page := h.viewRecords(lastID(t, view), tenant, owner, "")
	if page.status != http.StatusOK {
		t.Fatalf("grouped read: %d %s", page.status, page.raw)
	}
	if len(page.items()) != 3 {
		t.Fatalf("items = %d, want the three rows", len(page.items()))
	}
	if total, present := page.body["total"].(float64); !present || total != 3 {
		t.Fatalf("grouped read total = %v, want 3", page.body["total"])
	}
	// A grouped read is offset-only: the page must not hand over a cursor.
	if cursor, present := page.body["next_cursor"]; present && cursor != "" {
		t.Fatalf("a grouped page must not report a cursor: %v", cursor)
	}
	counts := groupCounts(t, page)
	if len(counts) != 2 || counts[canonicalJSON(t, "opt-a")] != 2 || counts[canonicalJSON(t, "opt-b")] != 1 {
		t.Fatalf("group counts = %v", counts)
	}

	// The aggregate endpoint over the same table produces the same numbers.
	reference := h.aggregate(tableID, tenant, owner, map[string]any{
		"group_by": []string{f.stage},
		"metrics":  []map[string]any{{"fn": "count"}},
	})
	if reference.status != http.StatusOK {
		t.Fatalf("aggregate: %d %s", reference.status, reference.raw)
	}
	buckets, _ := reference.body["buckets"].([]any)
	if len(buckets) != len(counts) {
		t.Fatalf("aggregate buckets = %d, view groups = %d", len(buckets), len(counts))
	}
	for _, entry := range buckets {
		bucket, _ := entry.(map[string]any)
		key, _ := bucket["key"].(map[string]any)
		metrics, _ := bucket["metrics"].(map[string]any)
		if got := counts[canonicalJSON(t, key[f.stage])]; got != number(t, metrics["count"]) {
			t.Fatalf("group %v: view counts %v, aggregate counts %v", key[f.stage], got, metrics["count"])
		}
	}

	// The view filter narrows both sides: the summary counts only the rows the
	// page can return.
	filtered := h.createView(tableID, tenant, owner, map[string]any{
		"name": "按阶段（便宜）", "type": "grid",
		"config": map[string]any{
			"group":  []any{f.stage},
			"filter": map[string]any{"field": f.amount, "op": "lt", "value": 25},
		},
	})
	if filtered.status != http.StatusCreated {
		t.Fatalf("create filtered view: %d %s", filtered.status, filtered.raw)
	}
	narrowed := h.viewRecords(lastID(t, filtered), tenant, owner, "")
	if narrowed.status != http.StatusOK || len(narrowed.items()) != 2 {
		t.Fatalf("filtered grouped read = %d %s", narrowed.status, narrowed.raw)
	}
	counts = groupCounts(t, narrowed)
	if len(counts) != 2 || counts[canonicalJSON(t, "opt-a")] != 1 || counts[canonicalJSON(t, "opt-b")] != 1 {
		t.Fatalf("filtered group counts = %v", counts)
	}
	reference = h.aggregate(tableID, tenant, owner, map[string]any{
		"filter":   map[string]any{"field": f.amount, "op": "lt", "value": 25},
		"group_by": []string{f.stage},
		"metrics":  []map[string]any{{"fn": "count"}},
	})
	if reference.status != http.StatusOK {
		t.Fatalf("filtered aggregate: %d %s", reference.status, reference.raw)
	}
	for _, entry := range reference.body["buckets"].([]any) {
		bucket, _ := entry.(map[string]any)
		key, _ := bucket["key"].(map[string]any)
		metrics, _ := bucket["metrics"].(map[string]any)
		if got := counts[canonicalJSON(t, key[f.stage])]; got != number(t, metrics["count"]) {
			t.Fatalf("filtered group %v: view %v, aggregate %v", key[f.stage], got, metrics["count"])
		}
	}

	// An ungrouped view never reports a summary.
	plain := h.viewRecords(h.listViews(tableID, tenant, owner).item(0)["id"].(string), tenant, owner, "")
	if _, present := plain.body["groups"]; present {
		t.Fatalf("an ungrouped read must not carry groups: %s", plain.raw)
	}
}

// TestGroupedViewOrdersByGroupKeyThenViewSort pins the item order of a grouped
// read: the group key first, then the view sort, then the stable tiebreak. The
// order survives offset pagination, and a cursor is refused.
func TestGroupedViewOrdersByGroupKeyThenViewSort(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	f := newGroupFixture(h, tenant, owner, tableID)
	f.seed(h, tenant, owner, tableID, primary.ID)

	view := h.createView(tableID, tenant, owner, map[string]any{
		"name": "阶段倒序金额", "type": "grid",
		"config": map[string]any{
			"group": []any{f.stage},
			"sort":  []any{map[string]any{"field": f.amount, "direction": "desc"}},
		},
	})
	if view.status != http.StatusCreated {
		t.Fatalf("create ordered grouped view: %d %s", view.status, view.raw)
	}
	viewID := lastID(t, view)
	page := h.viewRecords(viewID, tenant, owner, "")
	if page.status != http.StatusOK {
		t.Fatalf("grouped read: %d %s", page.status, page.raw)
	}
	// "opt-a" < "opt-b", so the two A rows come first, each ordered by the
	// descending amount; the B row closes the page.
	wantNotes := []string{"third", "first", "second"}
	gotNotes := make([]string, 0, len(page.items()))
	for _, item := range page.items() {
		record, _ := item.(map[string]any)
		gotNotes = append(gotNotes, dataOf(record)[f.note].(string))
	}
	if !equalStrings(gotNotes, wantNotes) {
		t.Fatalf("item order = %v, want %v", gotNotes, wantNotes)
	}

	// Offset pagination walks the same order, and a grouped page hands no
	// cursor over.
	first := h.viewRecords(viewID, tenant, owner, "limit=2")
	if first.status != http.StatusOK || len(first.items()) != 2 {
		t.Fatalf("first page = %d %s", first.status, first.raw)
	}
	if cursor, present := first.body["next_cursor"]; present && cursor != "" {
		t.Fatalf("a grouped page must not report a cursor: %v", cursor)
	}
	second := h.viewRecords(viewID, tenant, owner, "limit=2&offset=2")
	if second.status != http.StatusOK || len(second.items()) != 1 {
		t.Fatalf("second page = %d %s", second.status, second.raw)
	}
	combined := append(recordIDs(first), recordIDs(second)...)
	if !equalStrings(combined, recordIDs(page)) {
		t.Fatalf("offset pages = %v, want the unpaged order %v", combined, recordIDs(page))
	}

	// A grouped read is offset-only: a cursor is the documented 422.
	refused := h.viewRecords(viewID, tenant, owner, "cursor=v1.e30.e30")
	if refused.status != http.StatusUnprocessableEntity || refused.code() != "pagination.cursor_unsupported" {
		t.Fatalf("grouped cursor = %d %s, want 422 pagination.cursor_unsupported", refused.status, refused.code())
	}
}

// TestGroupedViewOrdersByMultiValueAndTwoDimensions pins the point a
// sort-key-only implementation cannot reach: a multi select, a checkbox and a
// two-dimension grouping are all ordered by the stored value, so the items
// sequence and the summary sequence agree exactly.
func TestGroupedViewOrdersByMultiValueAndTwoDimensions(t *testing.T) {
	h := newHarness(t)
	tnt := h.tenant()
	tenant, owner := tnt.TenantID, tnt.UserID
	liftRateLimit(h, tenant)
	_, tableID := h.workTable(tnt)
	primary := h.primaryField(tenant, owner, tableID)
	f := newGroupFixture(h, tenant, owner, tableID)
	f.seed(h, tenant, owner, tableID, primary.ID)

	cases := []struct {
		name       string
		dimensions []string
	}{
		{"multi-select", []string{f.tags}},
		{"checkbox", []string{f.done}},
		{"two-dimensions", []string{f.stage, f.tags}},
	}
	for _, c := range cases {
		view := h.createView(tableID, tenant, owner, map[string]any{
			"name": "分组 " + c.name, "type": "grid",
			"config": map[string]any{"group": c.dimensions},
		})
		if view.status != http.StatusCreated {
			t.Fatalf("%s: create grouped view: %d %s", c.name, view.status, view.raw)
		}
		page := h.viewRecords(lastID(t, view), tenant, owner, "")
		if page.status != http.StatusOK {
			t.Fatalf("%s: grouped read: %d %s", c.name, page.status, page.raw)
		}
		if len(page.groups()) == 0 {
			t.Fatalf("%s: the read carries no group summary: %s", c.name, page.raw)
		}
		want := summaryOrder(t, page, c.dimensions)
		got := firstAppearance(t, page.items(), c.dimensions)
		if !equalStrings(got, want) {
			t.Fatalf("%s: item order %v does not follow the summary order %v", c.name, got, want)
		}
		// Every group of the summary is present on the page, and no other one.
		if len(got) != len(want) {
			t.Fatalf("%s: %d groups on the page, %d in the summary", c.name, len(got), len(want))
		}
	}
}
