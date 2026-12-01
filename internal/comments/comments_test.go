package comments_test

import (
	"context"
	"net/http"
	"strings"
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
	var seq int64
	if err := h.Pool.QueryRow(context.Background(), "SELECT seq FROM tables WHERE id=$1", f.TableID).Scan(&seq); err != nil {
		t.Fatalf("read table seq: %v", err)
	}
	if seq != 1 {
		t.Fatalf("table seq after one record and one comment = %d, want 1", seq)
	}
	var operations int
	var version int64
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM operations WHERE table_id=$1", f.TableID).Scan(&operations); err != nil {
		t.Fatalf("count operations: %v", err)
	}
	if operations != 1 {
		t.Fatalf("operations after one record and one comment = %d, want the record write only", operations)
	}
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT version FROM records WHERE id=$1", f.RecordID).Scan(&version); err != nil {
		t.Fatalf("read record version: %v", err)
	}
	if version != 1 {
		t.Fatalf("record version after one comment = %d, want 1", version)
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

// A reply carries the comment it answered and the thread root. A reply to a
// reply stays in the same thread instead of opening a second level, and a
// parent from another record is refused: a thread never spans records.
func TestReplyThread(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()

	root := h.postComment(f, f.OwnerID, map[string]any{"body": "根评论"})
	if root.status != http.StatusCreated {
		t.Fatalf("create root = %d %s", root.status, root.raw)
	}
	rootID, _ := root.body["id"].(string)

	reply := h.postComment(f, f.OwnerID, map[string]any{"body": "回复", "parent_id": rootID})
	if reply.status != http.StatusCreated {
		t.Fatalf("create reply = %d %s", reply.status, reply.raw)
	}
	if got, _ := reply.body["parent_id"].(string); got != rootID {
		t.Fatalf("reply parent_id = %q, want %q", got, rootID)
	}
	if got, _ := reply.body["root_id"].(string); got != rootID {
		t.Fatalf("reply root_id = %q, want %q", got, rootID)
	}
	replyID, _ := reply.body["id"].(string)

	nested := h.postComment(f, f.OwnerID, map[string]any{"body": "回复的回复", "parent_id": replyID})
	if nested.status != http.StatusCreated {
		t.Fatalf("create nested reply = %d %s", nested.status, nested.raw)
	}
	if got, _ := nested.body["root_id"].(string); got != rootID {
		t.Fatalf("nested reply root_id = %q, want the thread root %q", got, rootID)
	}
	if got, _ := nested.body["parent_id"].(string); got != replyID {
		t.Fatalf("nested reply parent_id = %q, want the reply it answered %q", got, replyID)
	}

	// The whole thread stays in one list, in creation order.
	list := h.listComments(f, f.OwnerID, "")
	if len(list.items()) != 3 {
		t.Fatalf("thread items = %d, want 3: %s", len(list.items()), list.raw)
	}
	if list.item(2)["id"] != nested.body["id"] {
		t.Fatalf("thread order = %s, want the nested reply last", list.raw)
	}

	// A parent of another record is a 422 on parent_id, not a silent thread.
	otherRecord := h.anotherRecord(f)
	foreign := h.postComment(fixture{TenantID: f.TenantID, OwnerID: f.OwnerID,
		AppID: f.AppID, TableID: f.TableID, RecordID: otherRecord}, f.OwnerID,
		map[string]any{"body": "别的记录的评论"})
	if foreign.status != http.StatusCreated {
		t.Fatalf("create foreign comment = %d %s", foreign.status, foreign.raw)
	}
	crossed := h.postComment(f, f.OwnerID, map[string]any{
		"body": "跨记录回复", "parent_id": foreign.body["id"],
	})
	if crossed.status != http.StatusUnprocessableEntity {
		t.Fatalf("cross-record reply = %d %s, want 422", crossed.status, crossed.raw)
	}
	fields, _ := crossed.details()["fields"].([]any)
	if len(fields) != 1 {
		t.Fatalf("cross-record reply details = %v, want one field error", crossed.details())
	}
	if member, _ := fields[0].(map[string]any)["field"].(string); member != "parent_id" {
		t.Fatalf("cross-record reply member = %q, want parent_id", member)
	}
}

// Editing is limited to the author and to a holder of comment:manage; the
// resolve flag is a second editable member, and a body that is empty or too
// long is refused before anything is written.
func TestUpdateComment(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	member := h.user(f.TenantID, "member")
	h.bindRole(f, member, map[string][]string{
		"table":  {"read", "comment:create"},
		"record": {"read"},
	})

	mine := h.postComment(f, member, map[string]any{"body": "我的评论"})
	if mine.status != http.StatusCreated {
		t.Fatalf("create own comment = %d %s", mine.status, mine.raw)
	}
	mineID, _ := mine.body["id"].(string)
	edited := h.patchComment(f.TenantID, member, mineID, map[string]any{"body": "改过的评论"})
	if edited.status != http.StatusOK {
		t.Fatalf("author edit = %d %s", edited.status, edited.raw)
	}
	if got, _ := edited.body["body"].(string); got != "改过的评论" {
		t.Fatalf("edited body = %q", got)
	}

	// The resolve flag records who resolved the thread and clears on undo.
	resolved := h.patchComment(f.TenantID, member, mineID, map[string]any{"resolved": true})
	if resolved.status != http.StatusOK {
		t.Fatalf("resolve = %d %s", resolved.status, resolved.raw)
	}
	if _, ok := resolved.body["resolved_at"].(string); !ok {
		t.Fatalf("resolved_at is missing: %s", resolved.raw)
	}
	if got, _ := resolved.body["resolved_by"].(string); got != member {
		t.Fatalf("resolved_by = %q, want %q", got, member)
	}
	reopened := h.patchComment(f.TenantID, member, mineID, map[string]any{"resolved": false})
	if reopened.status != http.StatusOK {
		t.Fatalf("unresolve = %d %s", reopened.status, reopened.raw)
	}
	for _, absent := range []string{"resolved_at", "resolved_by"} {
		if _, ok := reopened.body[absent]; ok {
			t.Fatalf("%s must be cleared on reopen: %s", absent, reopened.raw)
		}
	}

	// A member without comment:manage may not edit someone else's comment.
	foreign := h.postComment(f, f.OwnerID, map[string]any{"body": "所有人的评论"})
	if foreign.status != http.StatusCreated {
		t.Fatalf("create owner comment = %d %s", foreign.status, foreign.raw)
	}
	denied := h.patchComment(f.TenantID, member, foreign.body["id"].(string),
		map[string]any{"body": "越权修改"})
	if denied.status != http.StatusForbidden || denied.code() != "perm.denied" {
		t.Fatalf("non-author edit = %d %s, want 403 perm.denied", denied.status, denied.raw)
	}
	// The owner holds comment:manage and may edit any comment of the table.
	managed := h.patchComment(f.TenantID, f.OwnerID, mineID, map[string]any{"body": "管理员改的"})
	if managed.status != http.StatusOK {
		t.Fatalf("manager edit = %d %s", managed.status, managed.raw)
	}

	// Validation happens before the write, so a refused body leaves the stored
	// one untouched.
	blank := h.patchComment(f.TenantID, member, mineID, map[string]any{"body": "   "})
	if blank.status != http.StatusUnprocessableEntity {
		t.Fatalf("blank body = %d %s, want 422", blank.status, blank.raw)
	}
	long := h.patchComment(f.TenantID, member, mineID,
		map[string]any{"body": strings.Repeat("字", 10001)})
	if long.status != http.StatusUnprocessableEntity {
		t.Fatalf("overlong body = %d %s, want 422", long.status, long.raw)
	}
	kept := h.listComments(f, member, "")
	if got, _ := kept.item(0)["body"].(string); got != "管理员改的" {
		t.Fatalf("stored body after refused edits = %q", got)
	}

	missing := h.patchComment(f.TenantID, member, "cmt_missing", map[string]any{"body": "x"})
	if missing.status != http.StatusNotFound || missing.code() != "comment.not_found" {
		t.Fatalf("unknown comment = %d %s, want 404 comment.not_found", missing.status, missing.raw)
	}
}

// Deleting is a soft delete: the comment leaves the list, the row stays for the
// audit trail, and the author or a comment manager is the only one who may do
// it. A deleted comment answers comment.not_found from then on.
func TestDeleteCommentIsSoft(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	member := h.user(f.TenantID, "member")
	h.bindRole(f, member, map[string][]string{
		"table":  {"read", "comment:create"},
		"record": {"read"},
	})

	mine := h.postComment(f, member, map[string]any{"body": "我的评论"})
	owned := h.postComment(f, f.OwnerID, map[string]any{"body": "所有人的评论"})
	if mine.status != http.StatusCreated || owned.status != http.StatusCreated {
		t.Fatalf("create comments = %d %s / %d %s", mine.status, mine.raw, owned.status, owned.raw)
	}
	mineID, _ := mine.body["id"].(string)
	ownedID, _ := owned.body["id"].(string)

	denied := h.deleteComment(f.TenantID, member, ownedID)
	if denied.status != http.StatusForbidden || denied.code() != "perm.denied" {
		t.Fatalf("non-author delete = %d %s, want 403 perm.denied", denied.status, denied.raw)
	}
	deleted := h.deleteComment(f.TenantID, member, mineID)
	if deleted.status != http.StatusNoContent {
		t.Fatalf("author delete = %d %s, want 204", deleted.status, deleted.raw)
	}

	list := h.listComments(f, f.OwnerID, "")
	if len(list.items()) != 1 || list.item(0)["id"] != ownedID {
		t.Fatalf("list after delete = %s, want only the surviving comment", list.raw)
	}
	if total, _ := list.body["total"].(float64); total != 1 {
		t.Fatalf("total after delete = %v, want 1", list.body["total"])
	}

	// The row is kept: the audit trail points at it.
	var softDeleted bool
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT deleted_at IS NOT NULL FROM comments WHERE id=$1", mineID).Scan(&softDeleted); err != nil {
		t.Fatalf("read deleted_at: %v", err)
	}
	if !softDeleted {
		t.Fatal("the deleted comment row is gone; a delete must be soft")
	}
	if got := h.auditCount(f.TenantID, "comment.delete"); got != 1 {
		t.Fatalf("comment.delete audit rows = %d, want 1", got)
	}

	again := h.deleteComment(f.TenantID, f.OwnerID, mineID)
	if again.status != http.StatusNotFound || again.code() != "comment.not_found" {
		t.Fatalf("repeated delete = %d %s, want 404 comment.not_found", again.status, again.raw)
	}

	// comment:manage reaches any comment of the table.
	theirs := h.postComment(f, member, map[string]any{"body": "又一条"})
	if theirs.status != http.StatusCreated {
		t.Fatalf("create comment = %d %s", theirs.status, theirs.raw)
	}
	byManager := h.deleteComment(f.TenantID, f.OwnerID, theirs.body["id"].(string))
	if byManager.status != http.StatusNoContent {
		t.Fatalf("manager delete = %d %s, want 204", byManager.status, byManager.raw)
	}
}

// Publishing needs table comment:create on top of the record read, and a record
// outside the caller's row predicate is a 404 on both the write and the read
// path: a comment endpoint never leaks the existence of a row.
func TestCommentPermissionsAndVisibility(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	title := h.primaryFieldID(f)

	// A reader of the table without comment:create may list but not comment.
	reader := h.user(f.TenantID, "reader")
	h.bindRole(f, reader, map[string][]string{"table": {"read"}, "record": {"read"}})
	denied := h.postComment(f, reader, map[string]any{"body": "没有权限"})
	if denied.status != http.StatusForbidden || denied.code() != "perm.denied" {
		t.Fatalf("comment without comment:create = %d %s, want 403 perm.denied", denied.status, denied.raw)
	}
	if listed := h.listComments(f, reader, ""); listed.status != http.StatusOK {
		t.Fatalf("list without comment:create = %d %s, want 200", listed.status, listed.raw)
	}

	// A row predicate that excludes the record hides it from the comment
	// surface: the answer is the record read's 404, not a permission leak.
	outsider := h.user(f.TenantID, "outsider")
	h.bindScopedRole(f, outsider, map[string][]string{"table": {"read", "comment:create"}, "record": {"read"}},
		map[string]any{"field": title, "op": "eq", "value": "不匹配"})
	hidden := h.postComment(f, outsider, map[string]any{"body": "看不见的记录"})
	if hidden.status != http.StatusNotFound || hidden.code() != "resource.not_found" {
		t.Fatalf("comment on an invisible record = %d %s, want 404 resource.not_found", hidden.status, hidden.raw)
	}
	if listed := h.listComments(f, outsider, ""); listed.status != http.StatusNotFound {
		t.Fatalf("list of an invisible record = %d %s, want 404", listed.status, listed.raw)
	}

	// A cell comment names an active field of the table; anything else is a
	// validation failure on field_id.
	cell := h.postComment(f, f.OwnerID, map[string]any{"body": "单元格评论", "field_id": title})
	if cell.status != http.StatusCreated {
		t.Fatalf("cell comment = %d %s", cell.status, cell.raw)
	}
	if got, _ := cell.body["field_id"].(string); got != title {
		t.Fatalf("cell comment field_id = %q, want %q", got, title)
	}
	unknown := h.postComment(f, f.OwnerID, map[string]any{"body": "x", "field_id": "fld_missing"})
	if unknown.status != http.StatusUnprocessableEntity {
		t.Fatalf("unknown field = %d %s, want 422", unknown.status, unknown.raw)
	}
	fields, _ := unknown.details()["fields"].([]any)
	if len(fields) != 1 {
		t.Fatalf("unknown field details = %v", unknown.details())
	}
	if member, _ := fields[0].(map[string]any)["field"].(string); member != "field_id" {
		t.Fatalf("unknown field member = %q, want field_id", member)
	}
}

// One record holds at most 1,000 active comments. The attempt that would cross
// the cap is a 409 that reports the count it would have produced and the cap,
// and it leaves neither a comment nor an audit row behind.
func TestCommentCountCap(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()

	first := h.postComment(f, f.OwnerID, map[string]any{"body": "第一条"})
	if first.status != http.StatusCreated {
		t.Fatalf("create first comment = %d %s", first.status, first.raw)
	}
	// Fill the record up to the cap without paying for 999 HTTP round trips;
	// the cap itself is enforced by the endpoint under test.
	if _, err := h.Pool.Exec(context.Background(),
		"INSERT INTO comments (id, tenant_id, app_id, table_id, record_id, author_id, body, mentions, created_at, updated_at) "+
			"SELECT 'cmt_bulk_'||g, $1, $2, $3, $4, $5, 'bulk '||g, '[]'::jsonb, now(), now() "+
			"FROM generate_series(1,999) g",
		f.TenantID, f.AppID, f.TableID, f.RecordID, f.OwnerID); err != nil {
		t.Fatalf("fill comments: %v", err)
	}

	over := h.postComment(f, f.OwnerID, map[string]any{"body": "第 1001 条"})
	if over.status != http.StatusConflict || over.code() != "limit.comment_count_exceeded" {
		t.Fatalf("comment over the cap = %d %s, want 409 limit.comment_count_exceeded", over.status, over.raw)
	}
	if current, _ := over.details()["current"].(float64); current != 1001 {
		t.Fatalf("details.current = %v, want 1001", over.details()["current"])
	}
	if limit, _ := over.details()["limit"].(float64); limit != 1000 {
		t.Fatalf("details.limit = %v, want 1000", over.details()["limit"])
	}

	var stored int
	if err := h.Pool.QueryRow(context.Background(),
		"SELECT count(*) FROM comments WHERE record_id=$1 AND deleted_at IS NULL", f.RecordID).Scan(&stored); err != nil {
		t.Fatalf("count comments: %v", err)
	}
	if stored != 1000 {
		t.Fatalf("stored comments = %d, want the cap 1000 (the refused write left no row)", stored)
	}
	if got := h.auditCount(f.TenantID, "comment.create"); got != 1 {
		t.Fatalf("comment.create audit rows = %d, want 1: the refused write left no audit row", got)
	}
}
