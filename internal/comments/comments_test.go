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
