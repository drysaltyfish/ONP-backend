// The M2 milestone acceptance run, part 2: the collaboration steps of spec §9.1 —
// two clients converging on one text cell, comments with mentions and notifications, and
// field level history with record and table restore.
package app_test

import (
	"github.com/bitnp/onp-backend/internal/crdt"
	"github.com/bitnp/onp-backend/internal/testutil"
	"net/http"
	"testing"
)

// TestM2Step3CollaborativeTextConverges is step three of spec §9.1: two clients
// type into different positions of the same text cell and both keep every
// character, and a client that dropped the connection catches up by sending the
// state vector it left with.
func TestM2Step3CollaborativeTextConverges(t *testing.T) {
	run := newM2Run(t)
	table := run.newM2Table()
	field := table.title
	created := run.record(table.tableID, map[string]any{field: "AB"})
	recordID := m2String(t, created, "id")
	version := int(m2Float(t, created, "version"))

	// Two clients open the same cell. The first sync of each carries no state
	// vector, so the server answers with a snapshot; the text is the one the
	// record already holds.
	first := run.owner.textPeer(table.tableID)
	snapshot := first.sync(recordID, field)
	if typ, _ := snapshot["type"].(string); typ != "text_snapshot" {
		t.Fatalf("the first sync answered %q, want text_snapshot: %v", typ, snapshot)
	}
	if got := first.text(); got != "AB" {
		t.Fatalf("the first client synced %q, want AB", got)
	}
	second := run.owner.textPeer(table.tableID)
	second.sync(recordID, field)
	if got := second.text(); got != "AB" {
		t.Fatalf("the second client synced %q, want AB", got)
	}

	// Each client types at a different end of the text. A character level merge
	// keeps both insertions; the byte ranges of the two edits never overlap.
	front := first.edit(func(doc *crdt.Doc) { doc.Insert(0, "X") })
	first.sendTextOp("acc-text-1", recordID, field, version, front)
	first.next("op_applied")
	second.next("op_applied")
	if got := first.text(); got != "XAB" {
		t.Fatalf("the first client reads %q after its own edit, want XAB", got)
	}
	if got := second.text(); got != "XAB" {
		t.Fatalf("the second client did not converge on the first edit: %q", got)
	}

	back := second.edit(func(doc *crdt.Doc) { doc.Append("Y") })
	second.sendTextOp("acc-text-2", recordID, field, version, back)
	first.next("op_applied")
	second.next("op_applied")
	if got, want := first.text(), "XABY"; got != want {
		t.Fatalf("the first client converged on %q, want %q", got, want)
	}
	if got, want := second.text(), "XABY"; got != want {
		t.Fatalf("the second client converged on %q, want %q", got, want)
	}

	// The second client drops its connection. The first keeps typing; the
	// reconnecting client asks with the state vector it left with and receives
	// only what it missed.
	staleDoc, staleVector := second.doc, second.sv
	if err := second.conn.Close(); err != nil {
		t.Fatalf("close the second client: %v", err)
	}
	tail := first.edit(func(doc *crdt.Doc) { doc.Append("Z") })
	first.sendTextOp("acc-text-3", recordID, field, version, tail)
	first.next("op_applied")
	if got, want := first.text(), "XABYZ"; got != want {
		t.Fatalf("the first client reads %q, want %q", got, want)
	}

	reconnected := run.owner.textPeerWith(table.tableID, staleDoc, staleVector)
	delta := reconnected.sync(recordID, field)
	if typ, _ := delta["type"].(string); typ != "text_update" {
		t.Fatalf("the catch-up answered %q, want the incremental text_update: %v", typ, delta)
	}
	if got, want := reconnected.text(), first.text(); got != want {
		t.Fatalf("the reconnected client reads %q, want %q", got, want)
	}

	// Every client sent the same content, so the stored cell holds all five
	// characters exactly once. The rendered text is the derived value a plain
	// REST read serves.
	stored := run.owner.do(http.MethodGet, "/v1/tables/"+table.tableID+"/records/"+recordID, nil).must(http.StatusOK)
	if got, want := m2String(t, m2Data(t, stored.body), field), first.text(); got != want {
		t.Fatalf("the stored text is %q, the clients agree on %q", got, want)
	}
	if got, want := m2String(t, m2Data(t, stored.body), field), "XABYZ"; got != want {
		t.Fatalf("the merged text is %q, want %q", got, want)
	}
}

// newMember creates one tenant member through the API and signs the account in.
// The member starts with no binding, so it can see nothing until a case grants
// it a role: that is what makes the mention cases meaningful.
func (r *m2Run) newMember(username string) *m2Client {
	r.t.Helper()
	created := r.owner.do(http.MethodPost, "/v1/users", map[string]any{
		"username": username, "email": username + "@example.test",
		"password": testutil.DefaultPassword,
	}).must(http.StatusCreated)
	member := r.anonymous().signIn(username, testutil.DefaultPassword)
	if got, want := member.userID(), created.id(); got != want {
		r.t.Fatalf("the member session is %s, the created user %s", got, want)
	}
	return member
}

// grantTable binds a custom role with the given table actions to one member on
// one table, which is the only level a scoped role can be bound to.
func (r *m2Run) grantTable(member *m2Client, appID, tableID string, actions []string) {
	r.t.Helper()
	r.grantTableScoped(member, appID, tableID, actions, nil)
}

// grantTableScoped additionally carries a row predicate, so the binding reaches
// a subset of the rows of the table.
func (r *m2Run) grantTableScoped(member *m2Client, appID, tableID string, actions []string, predicate map[string]any) {
	r.t.Helper()
	input := map[string]any{
		"name": "acceptance-reader-" + member.userID(),
		"permissions": map[string][]string{
			"table":  append([]string{"read"}, actions...),
			"record": {"read"},
		},
	}
	if predicate != nil {
		input["row_predicate"] = predicate
	}
	role := r.owner.do(http.MethodPost, "/v1/apps/"+appID+"/roles", input).must(http.StatusCreated)
	r.owner.do(http.MethodPost, "/v1/apps/"+appID+"/role-bindings", map[string]any{
		"role_id": role.id(), "principal_type": "user", "principal_id": member.userID(),
		"resource_type": "table", "resource_id": tableID,
	}).must(http.StatusCreated)
}

// auditRows lists the audit entries of one action.
func (r *m2Run) auditRows(action string) []map[string]any {
	r.t.Helper()
	return r.owner.do(http.MethodGet, "/v1/admin/audit?action="+action, nil).must(http.StatusOK).items()
}

// TestM2Step4CommentsMentionsAndNotifications is step four of spec §9.1: a
// comment carries a structured mention, the mentioned reader finds one unread
// notification and can mark it read, and a mentioned account without record
// permission receives nothing while the body keeps the plain text.
func TestM2Step4CommentsMentionsAndNotifications(t *testing.T) {
	run := newM2Run(t)
	table := run.newM2Table()
	record := run.record(table.tableID, map[string]any{table.title: "被讨论的任务"})
	recordID := m2String(t, record, "id")

	member := run.newMember("acceptance-member")
	run.grantTable(member, table.appID, table.tableID, []string{"comment:create"})
	// The outsider may read the table but only the rows its row predicate admits,
	// so the discussed record stays outside everything the account can reach.
	outsider := run.newMember("acceptance-outsider")
	run.grantTableScoped(outsider, table.appID, table.tableID, []string{"comment:create"}, map[string]any{
		"and": []map[string]any{{"field": table.stage, "op": "eq", "value": "opt-doing"}},
	})

	// The comment names both accounts. The member may read the record, so the
	// mention notifies; the outsider may not, so the mention stays plain text.
	comment := run.owner.do(http.MethodPost, "/v1/records/"+recordID+"/comments", map[string]any{
		"body":     "@acceptance-member 请确认这条任务；@acceptance-outsider 你看不到这里",
		"mentions": []string{member.userID(), outsider.userID()},
	}).must(http.StatusCreated)
	commentID := comment.id()
	if got, want := comment.text("body"), "@acceptance-member 请确认这条任务；@acceptance-outsider 你看不到这里"; got != want {
		t.Fatalf("the stored body is %q, want the plain text %q", got, want)
	}

	// The mentioned reader has one unread mention of this comment.
	unread := member.do(http.MethodGet, "/v1/notifications?unread_only=true", nil).must(http.StatusOK)
	items := unread.items()
	if len(items) != 1 {
		t.Fatalf("the mentioned member has %d unread notifications, want 1: %s", len(items), unread.raw)
	}
	notification := items[0]
	if got := m2String(t, notification, "kind"); got != "mention" {
		t.Fatalf("notification kind = %q, want mention", got)
	}
	if got := m2String(t, notification, "actor_id"); got != run.user {
		t.Fatalf("notification actor = %q, want the comment author %q", got, run.user)
	}
	if got := m2String(t, notification, "resource_type"); got != "comment" {
		t.Fatalf("notification resource_type = %q, want comment", got)
	}
	if got := m2String(t, notification, "resource_id"); got != commentID {
		t.Fatalf("notification resource = %q, want the comment %q", got, commentID)
	}
	if payload := m2Object(t, notification, "payload"); m2String(t, payload, "record_id") != recordID {
		t.Fatalf("notification payload names record %q, want %q", m2String(t, payload, "record_id"), recordID)
	}

	// The account that cannot read the record is never notified, and its inbox
	// report of the whole page proves the absence is the delivery rule and not a
	// filter of the unread view.
	outsiderInbox := outsider.do(http.MethodGet, "/v1/notifications", nil).must(http.StatusOK)
	if got := len(outsiderInbox.items()); got != 0 {
		t.Fatalf("the unreadable mention produced %d notifications, want 0: %s", got, outsiderInbox.raw)
	}

	// Reading the notification is permanent and the unread view follows.
	member.do(http.MethodPost, "/v1/notifications:read", map[string]any{
		"ids": []string{m2String(t, notification, "id")},
	}).must(http.StatusNoContent)
	if got := member.do(http.MethodGet, "/v1/notifications?unread_only=true", nil).must(http.StatusOK); len(got.items()) != 0 {
		t.Fatalf("the inbox still reports %d unread notifications: %s", len(got.items()), got.raw)
	}
	read := member.do(http.MethodGet, "/v1/notifications", nil).must(http.StatusOK).items()
	if len(read) != 1 {
		t.Fatalf("the read notification disappeared from the inbox: %s", member.do(http.MethodGet, "/v1/notifications", nil).raw)
	}
	if _, present := read[0]["read_at"]; !present {
		t.Fatalf("the marked notification carries no read_at: %v", read[0])
	}

	// A reply joins the thread of its parent (one level: a reply to a reply stays
	// in the same root) and the resolve flag closes the thread without deleting
	// the discussion.
	reply := member.do(http.MethodPost, "/v1/records/"+recordID+"/comments", map[string]any{
		"body": "收到，正在确认", "parent_id": commentID,
	}).must(http.StatusCreated)
	if got := m2String(t, reply.body, "root_id"); got != commentID {
		t.Fatalf("the reply root is %q, want %q: %s", got, commentID, reply.raw)
	}
	resolved := run.owner.do(http.MethodPatch, "/v1/comments/"+commentID, map[string]any{"resolved": true}).must(http.StatusOK)
	if resolved.member("resolved_at") == nil {
		t.Fatalf("a resolved comment carries no resolved_at: %s", resolved.raw)
	}
	thread := member.do(http.MethodGet, "/v1/records/"+recordID+"/comments", nil).must(http.StatusOK)
	if got := len(thread.items()); got != 2 {
		t.Fatalf("the thread lists %d comments, want the comment and its reply: %s", got, thread.raw)
	}

	// The publication left the audit row of the action it registered.
	if got := len(run.auditRows("comment.create")); got != 2 {
		t.Fatalf("comment.create audit rows = %d, want one per comment (2)", got)
	}
	if got := run.auditRows("notification.read"); len(got) != 1 {
		t.Fatalf("notification.read audit rows = %d, want 1", len(got))
	}

	// A comment on a record outside the caller's row predicate is the canonical
	// 404: the comment endpoint reuses the record read seam instead of inventing
	// a second visibility rule.
	denied := outsider.do(http.MethodPost, "/v1/records/"+recordID+"/comments", map[string]any{"body": "越权"})
	if code := denied.mustFail(http.StatusNotFound); code != "resource.not_found" {
		t.Fatalf("commenting on an unreadable record = %q, want resource.not_found", code)
	}
}

// latestSeq returns the newest table sequence, which is the target a restore of
// "everything up to now" names.
func (r *m2Run) latestSeq(tableID string) int64 {
	r.t.Helper()
	res := r.owner.do(http.MethodGet, "/v1/tables/"+tableID+"/history?limit=1", nil).must(http.StatusOK)
	items := res.items()
	if len(items) == 0 {
		r.t.Fatalf("the table has no history entry yet: %s", res.raw)
	}
	return int64(m2Float(r.t, items[0], "seq"))
}

// recordData reads one record and returns its cell values.
func (r *m2Run) recordData(tableID, recordID string) map[string]any {
	r.t.Helper()
	read := r.owner.do(http.MethodGet, "/v1/tables/"+tableID+"/records/"+recordID, nil).must(http.StatusOK)
	return m2Data(r.t, read.body)
}

// TestM2Step5HistoryAndRestore is step five of spec §9.1: one update of three
// fields leaves three old-value/new-value entries, and restoring the record to
// the point before that update puts every value back as a new write with a new
// record version. The table-level restore replays a whole table through the same
// rule and reports it as an asynchronous job.
func TestM2Step5HistoryAndRestore(t *testing.T) {
	run := newM2Run(t)
	table := run.newM2Table()
	created := run.record(table.tableID, map[string]any{
		table.title: "初始任务", table.amount: "1", table.stage: "opt-todo",
	})
	recordID := m2String(t, created, "id")
	target := run.latestSeq(table.tableID)

	// One update of three cells is one record version and three field level
	// entries, each carrying who changed it and the request that carried it.
	updated := run.owner.do(http.MethodPatch, "/v1/tables/"+table.tableID+"/records/"+recordID, map[string]any{
		"data": map[string]any{
			table.title: "改名任务", table.amount: "99", table.stage: "opt-done",
		},
		"version": 1,
	}).must(http.StatusOK)
	if got := m2Float(t, updated.body, "version"); got != 2 {
		t.Fatalf("the record version after one update is %v, want 2", got)
	}

	history := run.owner.do(http.MethodGet, "/v1/records/"+recordID+"/history", nil).must(http.StatusOK)
	entries := history.items()
	changes := make(map[string]map[string]any, 3)
	for _, entry := range entries {
		if m2Float(t, entry, "seq") <= float64(target) {
			continue
		}
		changes[m2String(t, entry, "field_id")] = entry
	}
	if len(changes) != 3 {
		t.Fatalf("the update left %d field entries, want 3: %s", len(changes), history.raw)
	}
	for field, want := range map[string]struct{ before, after string }{
		table.title:  {"初始任务", "改名任务"},
		table.amount: {"1", "99"},
		table.stage:  {"opt-todo", "opt-done"},
	} {
		entry, present := changes[field]
		if !present {
			t.Fatalf("the history has no entry for field %s: %s", field, history.raw)
		}
		if got := m2String(t, entry, "before"); got != want.before {
			t.Fatalf("the entry of %s reports before=%q, want %q", field, got, want.before)
		}
		if got := m2String(t, entry, "after"); got != want.after {
			t.Fatalf("the entry of %s reports after=%q, want %q", field, got, want.after)
		}
		if got := m2String(t, entry, "actor_id"); got != run.user {
			t.Fatalf("the entry of %s names actor %q, want %q", field, got, run.user)
		}
		if m2String(t, entry, "request_id") == "" {
			t.Fatalf("the entry of %s carries no request_id: %v", field, entry)
		}
	}

	// Restoring replays the values the record held at the target sequence. The
	// replay is a write: the version moves forward, it never rewinds.
	restored := run.owner.do(http.MethodPost, "/v1/records/"+recordID+"/history:restore", map[string]any{
		"to_seq": target,
	}).must(http.StatusOK)
	if got := m2Float(t, restored.body, "version"); got <= 2 {
		t.Fatalf("the restored record version is %v, want a new version above 2", got)
	}
	data := m2Data(t, restored.body)
	for field, want := range map[string]string{
		table.title: "初始任务", table.amount: "1", table.stage: "opt-todo",
	} {
		if got := m2String(t, data, field); got != want {
			t.Fatalf("the restored cell of %s is %q, want %q", field, got, want)
		}
	}
	afterRestore := run.owner.do(http.MethodGet, "/v1/records/"+recordID+"/history", nil).must(http.StatusOK).items()
	if len(afterRestore) <= len(entries) {
		t.Fatalf("the restore left no history entry: %d before, %d after", len(entries), len(afterRestore))
	}
	if newest := afterRestore[0]; m2String(t, newest, "after") != "初始任务" && m2String(t, newest, "after") != "1" && m2String(t, newest, "after") != "opt-todo" {
		t.Fatalf("the newest history entry is not the restore: %v", newest)
	}
	if got := len(run.auditRows("history.restore")); got != 1 {
		t.Fatalf("history.restore audit rows = %d, want 1", got)
	}

	// The table-level restore replays a whole table through the same rule. It is
	// a job, because replaying every record of a table is not request sized.
	second := run.record(table.tableID, map[string]any{table.title: "第二条", table.amount: "5"})
	secondID := m2String(t, second, "id")
	tableTarget := run.latestSeq(table.tableID)
	run.owner.do(http.MethodPatch, "/v1/tables/"+table.tableID+"/records/"+secondID, map[string]any{
		"data": map[string]any{table.amount: "55"}, "version": 1,
	}).must(http.StatusOK)
	job := run.owner.do(http.MethodPost, "/v1/tables/"+table.tableID+"/history:restore", map[string]any{
		"to_seq": tableTarget,
	}).must(http.StatusAccepted)
	finished := run.owner.waitJob(job.id())
	if got := m2String(t, finished, "status"); got != "succeeded" {
		t.Fatalf("the table restore job finished as %q: %v", got, finished)
	}
	if got := m2String(t, run.recordData(table.tableID, secondID), table.amount); got != "5" {
		t.Fatalf("the table restore left the amount at %q, want the replayed 5", got)
	}
	if got := len(run.auditRows("history.restore")); got < 2 {
		t.Fatalf("history.restore audit rows = %d, want the table restore too", got)
	}

	// A target outside the retention window is refused instead of replayed from
	// an incomplete log: a restore that cannot be exact must not look exact.
	stale := run.owner.do(http.MethodPost, "/v1/records/"+recordID+"/history:restore", map[string]any{
		"to_time": "2000-01-01T00:00:00Z",
	})
	if code := stale.mustFail(http.StatusUnprocessableEntity); code != "validation.history_unavailable" {
		t.Fatalf("restoring before the retention window = %q, want validation.history_unavailable", code)
	}
}
