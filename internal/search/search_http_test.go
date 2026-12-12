package search_test

import (
	"net/http"
	"strings"
	"testing"
)

// TestSearchFindsAProperNounAndHighlightsIt pins the headline behaviour: a
// business name is found by the same tokenizer that indexed it, and the response
// carries a fragment of the original text around the hit.
func TestSearchFindsAProperNounAndHighlightsIt(t *testing.T) {
	h := newHarness(t)
	target := h.record(map[string]any{
		"title": "网协维枢项目",
		"notes": "网协维枢报销流程说明，供新成员参考",
	})
	h.record(map[string]any{"title": "无关记录", "notes": "其他内容"})

	res := h.search("网协维枢", h.admin)
	if res.status != http.StatusOK {
		t.Fatalf("search = %d %s", res.status, res.raw)
	}
	ids := recordIDs(res)
	if len(ids) != 1 || ids[0] != target.ID {
		t.Fatalf("items = %v, want only %s: %s", ids, target.ID, res.raw)
	}
	if truncated, _ := res.body["truncated"].(bool); truncated {
		t.Fatalf("truncated = true for one hit")
	}
	fragments := fragmentsOf(res, target.ID, h.notes)
	if len(fragments) == 0 {
		t.Fatalf("no highlight for the matched field: %s", res.raw)
	}
	if !strings.Contains(fragments[0], "网协维枢") {
		t.Fatalf("fragment = %q, want the matched text", fragments[0])
	}
	// The primary field matched too, so it has its own fragments.
	if got := fragmentsOf(res, target.ID, h.title); len(got) == 0 {
		t.Fatalf("no highlight for the primary field: %s", res.raw)
	}
}

// TestSearchAnswersANaturalQuestion pins the query side of the token space: a
// question is not ANDed to nothing because its filler words are dropped, and the
// remaining terms still have to match together.
func TestSearchAnswersANaturalQuestion(t *testing.T) {
	h := newHarness(t)
	hit := h.record(map[string]any{
		"title": "申请报销",
		"notes": "申请报销需要提交发票和审批单",
	})
	h.record(map[string]any{"title": "申请权限", "notes": "账号申请需要主管审批"})

	res := h.search("怎么申请报销", h.admin)
	if res.status != http.StatusOK {
		t.Fatalf("search = %d %s", res.status, res.raw)
	}
	ids := recordIDs(res)
	if len(ids) != 1 || ids[0] != hit.ID {
		t.Fatalf("items = %v, want only %s: %s", ids, hit.ID, res.raw)
	}
}

// TestSearchKeepsTheSingleCharacterPolicy locks the documented product policy:
// a one character term that is not a function word is searched (recall), and a
// one character function word is an empty answer instead of an error.
func TestSearchKeepsTheSingleCharacterPolicy(t *testing.T) {
	h := newHarness(t)
	hit := h.record(map[string]any{"title": "网协维枢", "notes": "协会章程"})

	recalled := h.search("枢", h.admin)
	if recalled.status != http.StatusOK {
		t.Fatalf("single character search = %d %s", recalled.status, recalled.raw)
	}
	if ids := recordIDs(recalled); len(ids) != 1 || ids[0] != hit.ID {
		t.Fatalf("single character items = %v, want %s: %s", ids, hit.ID, recalled.raw)
	}

	filtered := h.search("的", h.admin)
	if filtered.status != http.StatusOK {
		t.Fatalf("function word search = %d %s", filtered.status, filtered.raw)
	}
	if ids := recordIDs(filtered); len(ids) != 0 {
		t.Fatalf("function word search returned %v, want an empty answer", ids)
	}
	if highlights, _ := filtered.body["highlights"].(map[string]any); len(highlights) != 0 {
		t.Fatalf("empty answer carries highlights: %s", filtered.raw)
	}
}

// TestSearchRefusesAQueryWithoutATerm keeps the documented 422 for an absent or
// blank q: an empty query is a client error, not an answer.
func TestSearchRefusesAQueryWithoutATerm(t *testing.T) {
	h := newHarness(t)
	h.record(map[string]any{"title": "报销", "notes": "流程"})
	for _, query := range []string{"", "   "} {
		res := h.search(query, h.admin)
		if res.status != http.StatusUnprocessableEntity || res.code() != "validation.search_query_empty" {
			t.Fatalf("search(%q) = %d %s, want 422 validation.search_query_empty", query, res.status, res.raw)
		}
	}
}

// TestSearchStaysInsideTheFieldAndRowPermissions pins the authorization of the
// search: a value the caller may not read never becomes a match and never shows
// up in the trimmed cells, and a row outside the predicate is invisible even
// when the term matches.
func TestSearchStaysInsideTheFieldAndRowPermissions(t *testing.T) {
	h := newHarness(t)
	reader := h.user("reader")
	createdBy := h.createdByField()
	h.scopedRole(reader,
		map[string][]string{"record": {"read", "create"}},
		map[string]any{"field": createdBy, "op": "eq", "value": reader},
		map[string]any{h.secret: map[string]any{"read": false}},
	)
	mine := h.recordAs(reader, map[string]any{
		"title":  "自己的记录",
		"notes":  "报销说明",
		"secret": "机密代号Z",
	})
	h.record(map[string]any{
		"title":  "别人的记录",
		"notes":  "报销说明",
		"secret": "机密代号Z",
	})

	// The readable term matches the reader's own row only.
	visible := h.search("报销", reader)
	if visible.status != http.StatusOK {
		t.Fatalf("search = %d %s", visible.status, visible.raw)
	}
	if ids := recordIDs(visible); len(ids) != 1 || ids[0] != mine.ID {
		t.Fatalf("items = %v, want only the reader's row %s: %s", ids, mine.ID, visible.raw)
	}
	items, _ := visible.body["items"].([]any)
	record, _ := items[0].(map[string]any)
	if _, leaked := dataOfRecord(record)[h.secret]; leaked {
		t.Fatalf("the search leaked an unreadable field: %s", visible.raw)
	}
	// The search shares the record projection, so it publishes the capability
	// too: this caller may create records but not update, so the hit is
	// read-only and the field list still names the cells a create may write.
	if canWrite, ok := record["can_write"].(bool); !ok || canWrite {
		t.Fatalf("search can_write = %v, want false for a caller without record:update", record["can_write"])
	}
	if fields, ok := record["fields_writable"].([]any); !ok {
		t.Fatalf("search fields_writable = %v, want an array", record["fields_writable"])
	} else if len(fields) == 0 {
		t.Fatalf("search fields_writable is empty, want the fields a create may write")
	}

	// A term that only lives in the unreadable field never matches, so search
	// cannot be used to probe it.
	hiddenField := h.search("机密代号Z", reader)
	if hiddenField.status != http.StatusOK {
		t.Fatalf("search on a hidden value = %d %s", hiddenField.status, hiddenField.raw)
	}
	if ids := recordIDs(hiddenField); len(ids) != 0 {
		t.Fatalf("search matched an unreadable field: %v", ids)
	}
	// A term that lives in a row outside the predicate never matches either.
	otherRow := h.record(map[string]any{"title": "唯一标记S", "notes": "别人的备注"})
	hiddenRow := h.search("唯一标记S", reader)
	if ids := recordIDs(hiddenRow); len(ids) != 0 {
		t.Fatalf("search matched a row outside the predicate: %v (%s)", ids, hiddenRow.raw)
	}
	// An explicit selection naming the unreadable field is the documented 403.
	forbidden := h.search("报销", reader, h.secret)
	if forbidden.status != http.StatusForbidden || forbidden.code() != "field.forbidden" {
		t.Fatalf("explicit unreadable field = %d %s, want 403 field.forbidden", forbidden.status, forbidden.raw)
	}
	// The owner still finds both rows: the fixture is not globally broken.
	ownerRes := h.search("唯一标记S", h.admin)
	if ids := recordIDs(ownerRes); len(ids) != 1 || ids[0] != otherRow.ID {
		t.Fatalf("owner search = %v, want %s", ids, otherRow.ID)
	}
	// The owner may update, so the same projection publishes a writable row.
	ownerItems, _ := ownerRes.body["items"].([]any)
	ownerRecord, _ := ownerItems[0].(map[string]any)
	if canWrite, ok := ownerRecord["can_write"].(bool); !ok || !canWrite {
		t.Fatalf("owner search can_write = %v, want true", ownerRecord["can_write"])
	}
	if fields, ok := ownerRecord["fields_writable"].([]any); !ok || len(fields) == 0 {
		t.Fatalf("owner search fields_writable = %v, want a non-empty array", ownerRecord["fields_writable"])
	}
}

// TestSearchFollowsAWriteAndADelete keeps the index inside the write
// transaction: a created record is searchable at once, an update moves the
// terms, and a deleted record stops matching.
func TestSearchFollowsAWriteAndADelete(t *testing.T) {
	h := newHarness(t)

	created := h.do(apiRequest{method: http.MethodPost, path: "/v1/tables/" + h.table + "/records",
		user: h.admin, body: map[string]any{"data": map[string]any{
			h.title: "临时报销草稿", h.notes: "临时报销草稿说明",
		}}})
	if created.status != http.StatusCreated {
		t.Fatalf("create record = %d %s", created.status, created.raw)
	}
	recordID, _ := created.body["id"].(string)
	version, _ := created.body["version"].(float64)
	if ids := recordIDs(h.search("临时报销", h.admin)); len(ids) != 1 || ids[0] != recordID {
		t.Fatalf("created record is not searchable: %v (%s)", ids, created.raw)
	}

	updated := h.do(apiRequest{method: http.MethodPatch,
		path: "/v1/tables/" + h.table + "/records/" + recordID, user: h.admin,
		body: map[string]any{"data": map[string]any{h.notes: "最终结算单说明"}, "version": int64(version)}})
	if updated.status != http.StatusOK {
		t.Fatalf("update record = %d %s", updated.status, updated.raw)
	}
	if ids := recordIDs(h.search("最终结算", h.admin)); len(ids) != 1 || ids[0] != recordID {
		t.Fatalf("the updated term is not searchable: %v (%s)", ids, updated.raw)
	}
	if ids := recordIDs(h.search("临时报销草稿说明", h.admin)); len(ids) != 0 {
		t.Fatalf("the replaced text still matches: %v", ids)
	}

	deleted := h.do(apiRequest{method: http.MethodDelete,
		path: "/v1/tables/" + h.table + "/records/" + recordID, user: h.admin})
	if deleted.status != http.StatusNoContent {
		t.Fatalf("delete record = %d %s", deleted.status, deleted.raw)
	}
	if ids := recordIDs(h.search("最终结算", h.admin)); len(ids) != 0 {
		t.Fatalf("a deleted record still matches: %v", ids)
	}
}

// TestSearchCarriesTheProtocolMetadata pins the response envelope and the page
// bounds of the resource: items, highlights and truncated, limit 20 by default
// and 100 at most.
func TestSearchCarriesTheProtocolMetadata(t *testing.T) {
	h := newHarness(t)
	for i := 0; i < 3; i++ {
		h.record(map[string]any{"title": "报销记录", "notes": "报销说明"})
	}
	res := h.search("报销", h.admin)
	for _, member := range []string{"items", "highlights", "truncated"} {
		if _, present := res.body[member]; !present {
			t.Fatalf("response has no %q member: %s", member, res.raw)
		}
	}
	if _, present := res.body["total"]; present {
		t.Fatalf("a search page has no total: %s", res.raw)
	}
	wide := h.searchLimit("报销", h.admin, 101)
	if wide.status != http.StatusUnprocessableEntity || wide.code() != "limit.page_size_exceeded" {
		t.Fatalf("limit 101 = %d %s, want 422 limit.page_size_exceeded", wide.status, wide.raw)
	}
	small := h.searchLimit("报销", h.admin, 2)
	if ids := recordIDs(small); len(ids) != 2 {
		t.Fatalf("limit 2 returned %v", ids)
	}
	if truncated, _ := small.body["truncated"].(bool); !truncated {
		t.Fatalf("truncated = false with three matches on a page of two: %s", small.raw)
	}
}
