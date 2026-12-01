package comments_test

import (
	"net/http"
	"testing"
)

// A comment on a record is published by a caller that may read the record and
// holds table comment:create; the response carries the stored comment and the
// audit entry is written with the business row.
func TestCreateRecordComment(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()

	res := h.postComment(f, f.OwnerID, map[string]any{"body": "第一条评论"})
	if res.status != http.StatusCreated {
		t.Fatalf("create comment = %d %s", res.status, res.raw)
	}
	comment := res.body
	if id, _ := comment["id"].(string); id == "" {
		t.Fatalf("comment has no id: %s", res.raw)
	}
	if got, _ := comment["record_id"].(string); got != f.RecordID {
		t.Fatalf("record_id = %q, want %q", got, f.RecordID)
	}
	if got, _ := comment["author_id"].(string); got != f.OwnerID {
		t.Fatalf("author_id = %q, want %q", got, f.OwnerID)
	}
	if got, _ := comment["body"].(string); got != "第一条评论" {
		t.Fatalf("body = %q", got)
	}
	// A fresh comment is unresolved and carries no reply links.
	for _, absent := range []string{"field_id", "parent_id", "root_id", "resolved_at", "resolved_by"} {
		if _, ok := comment[absent]; ok {
			t.Fatalf("%s must be absent on a top-level comment: %s", absent, res.raw)
		}
	}
	if mentions, ok := comment["mentions"].([]any); !ok || len(mentions) != 0 {
		t.Fatalf("mentions = %v, want an empty array", comment["mentions"])
	}
	if _, ok := comment["created_at"].(string); !ok {
		t.Fatalf("created_at is missing: %s", res.raw)
	}

	// A comment is not a record write: it does not advance the table sequence.
	if seq := h.tableSeq(f.TableID); seq != 1 {
		t.Fatalf("table seq after one record and one comment = %d, want 1", seq)
	}
	if got := h.auditCount(f.TenantID, "comment.create"); got != 1 {
		t.Fatalf("comment.create audit rows = %d, want 1", got)
	}
}

// The comment list of one record pages by offset in thread order and refuses a
// cursor: an offset resource cannot honour one, and silently serving the first
// page would look like the end of the thread.
func TestListRecordComments(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()

	first := h.postComment(f, f.OwnerID, map[string]any{"body": "第一条"})
	if first.status != http.StatusCreated {
		t.Fatalf("create first comment = %d %s", first.status, first.raw)
	}
	second := h.postComment(f, f.OwnerID, map[string]any{"body": "第二条"})
	if second.status != http.StatusCreated {
		t.Fatalf("create second comment = %d %s", second.status, second.raw)
	}

	res := h.listComments(f, f.OwnerID, "")
	if res.status != http.StatusOK {
		t.Fatalf("list comments = %d %s", res.status, res.raw)
	}
	if len(res.items()) != 2 {
		t.Fatalf("items = %d, want 2: %s", len(res.items()), res.raw)
	}
	if got := res.item(0)["id"]; got != first.body["id"] || res.item(1)["id"] != second.body["id"] {
		t.Fatalf("thread order = %v, want the creation order", res.raw)
	}
	if total, _ := res.body["total"].(float64); total != 2 {
		t.Fatalf("total = %v, want 2", res.body["total"])
	}

	page := h.listComments(f, f.OwnerID, "limit=1&offset=1")
	if page.status != http.StatusOK || len(page.items()) != 1 {
		t.Fatalf("offset page = %d %s", page.status, page.raw)
	}
	if page.item(0)["id"] != second.body["id"] {
		t.Fatalf("second page = %s, want the second comment", page.raw)
	}
	if total, _ := page.body["total"].(float64); total != 2 {
		t.Fatalf("page total = %v, want the unpaged total 2", page.body["total"])
	}

	cursor := h.listComments(f, f.OwnerID, "cursor=abc")
	if cursor.status != http.StatusUnprocessableEntity || cursor.code() != "pagination.cursor_unsupported" {
		t.Fatalf("cursor page = %d %s, want 422 pagination.cursor_unsupported", cursor.status, cursor.raw)
	}
}
