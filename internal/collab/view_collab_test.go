package collab_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
)

// The view configuration channel of ticket 12 (spec D2.9/D5.6). A view is not a
// record: its configuration has its own version space (views.version) and its
// frames never carry a table sequence. The channel is the same WebSocket
// connection, so the tests below use the collaboration console of the harness
// and observe the view frames next to it.

// createView creates one grid view of a table through the REST path and returns
// its id. The name must not collide with the default view of the table.
func (h *harness) createView(tableID, token, name string) string {
	h.t.Helper()
	res := h.rest(http.MethodPost, "/v1/tables/"+tableID+"/views", map[string]any{
		"name": name, "type": "grid",
	}, token)
	if res.status != http.StatusCreated {
		h.t.Fatalf("create view %q: %d %s", name, res.status, res.raw)
	}
	id := res.str("id")
	if id == "" {
		h.t.Fatalf("create view: no id in %s", res.raw)
	}
	return id
}

// shareView stores the visibility and the whitelist of one view.
func (h *harness) shareView(viewID, token, visibility string, subjects ...map[string]any) {
	h.t.Helper()
	if subjects == nil {
		subjects = []map[string]any{}
	}
	res := h.rest(http.MethodPatch, "/v1/views/"+viewID+"/sharing", map[string]any{
		"visibility": visibility, "subjects": subjects,
	}, token)
	if res.status != http.StatusOK {
		h.t.Fatalf("share view: %d %s", res.status, res.raw)
	}
}

// group creates one tenant group directly: the fixtures of this package only
// need the principal a whitelist names, not the group endpoints.
func (h *harness) group(tenantID, name string) string {
	h.t.Helper()
	id := testIDs.New()
	now := h.clk.Now()
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO groups (id, tenant_id, name, created_at) VALUES ($1,$2,$3,$4)",
		id, tenantID, name, now); err != nil {
		h.t.Fatalf("create group %s: %v", name, err)
	}
	return id
}

// addGroupMember puts one user into a group.
func (h *harness) addGroupMember(tenantID, groupID, userID string) {
	h.t.Helper()
	if _, err := h.pool.Exec(context.Background(),
		"INSERT INTO group_members (group_id, user_id, tenant_id, joined_at) VALUES ($1,$2,$3,$4)",
		groupID, userID, tenantID, h.clk.Now()); err != nil {
		h.t.Fatalf("add group member: %v", err)
	}
}

// bindViewRole grants one user a custom role on one table. The role name is
// explicit because two custom roles of the same test share one application and
// the generated fixture names may collide.
func (h *harness) bindViewRole(tenantID, adminID, appID, tableID, userID, name string, permissions map[string][]string) {
	h.t.Helper()
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	ctx = reqctx.WithUserID(ctx, adminID)
	ctx = reqctx.WithRequestID(ctx, "req-"+testIDs.New())
	role, err := h.policy.CreateRole(ctx, appID, policy.RoleInput{Name: name, Permissions: permissions})
	if err != nil {
		h.t.Fatalf("create role %s: %v", name, err)
	}
	if _, err := h.policy.CreateBinding(ctx, appID, policy.RoleBinding{
		RoleID: role.ID, PrincipalType: policy.PrincipalUser, PrincipalID: userID,
		ResourceType: policy.BindTable, ResourceID: tableID,
	}); err != nil {
		h.t.Fatalf("bind role %s: %v", name, err)
	}
}

// viewFrames drains one connection for a window and returns the frames of the
// wanted type. A gorilla connection cannot be read again after a read deadline
// expires, so a negative assertion is the last read of its connection.
func (c *client) viewFrames(typ string, d time.Duration) []frame {
	deadline := time.Now().Add(d)
	var out []frame
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return out
		}
		f, err := c.next(left)
		if err != nil {
			return out
		}
		if f.str("type") == typ {
			out = append(out, f)
		}
	}
}

// errorCode reads the error envelope of a REST response.
func (r apiResponse) errorCode() string {
	envelope, _ := r.body["error"].(map[string]any)
	code, _ := envelope["code"].(string)
	return code
}

// viewReadRole grants what a table member needs to watch the records of a table.
// A view frame is filtered by view:read, so a custom role is the only way to
// hold the table without it.
func viewReadRole() map[string][]string {
	return map[string][]string{
		"table":  {"read"},
		"record": {"read"},
		"view":   {"read"},
	}
}

// TestViewPatchBroadcastsWholeConfigToEverySubscriber pins D2.9: a committed
// view PATCH reaches every subscriber of the table as one view_op carrying the
// whole configuration and the new version, and it does so outside the record
// sequence.
func TestViewPatchBroadcastsWholeConfigToEverySubscriber(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	viewID := h.createView(tableID, token, "协同视图")
	seqBefore := h.tableSeq(tableID)
	opsBefore := h.countOperations(tableID)

	alice := h.dial(tableID, token)
	alice.hello(wait)
	bob := h.dial(tableID, token)
	bob.hello(wait)

	patched := h.rest(http.MethodPatch, "/v1/views/"+viewID, map[string]any{
		"config": map[string]any{
			"row_height": "tall",
			"fields":     []any{map[string]any{"field": title.ID, "hidden": true}},
		},
	}, token)
	if patched.status != http.StatusOK {
		t.Fatalf("patch view: %d %s", patched.status, patched.raw)
	}
	wantVersion := patched.number("version")
	if wantVersion < 2 {
		t.Fatalf("version = %d, want a bumped one", wantVersion)
	}

	for name, c := range map[string]*client{"alice": alice, "bob": bob} {
		f := c.waitFor(collab.FrameViewOp, wait)
		if got := f.str("view_id"); got != viewID {
			t.Fatalf("%s view_op view_id = %q, want %q", name, got, viewID)
		}
		if got := f.str("table_id"); got != tableID {
			t.Fatalf("%s view_op table_id = %q, want %q", name, got, tableID)
		}
		if got := f.number("version"); got != wantVersion {
			t.Fatalf("%s view_op version = %d, want %d", name, got, wantVersion)
		}
		if got := f.str("actor_id"); got != ownerID {
			t.Fatalf("%s view_op actor_id = %q, want %q", name, got, ownerID)
		}
		if f.str("at") == "" {
			t.Fatalf("%s view_op carries no at: %v", name, f.body)
		}
		config := f.obj("config")
		if config["row_height"] != "tall" {
			t.Fatalf("%s view_op config = %v, want the whole patched configuration", name, config)
		}
		settings, _ := config["fields"].([]any)
		if len(settings) != 1 {
			t.Fatalf("%s view_op config.fields = %v, want the stored field list", name, config["fields"])
		}
		entry, _ := settings[0].(map[string]any)
		if entry["field"] != title.ID || entry["hidden"] != true {
			t.Fatalf("%s view_op config.fields[0] = %v", name, entry)
		}
	}

	// The view configuration is not a record write: no sequence, no operation.
	if got := h.tableSeq(tableID); got != seqBefore {
		t.Fatalf("table seq = %d, want the unchanged %d", got, seqBefore)
	}
	if got := h.countOperations(tableID); got != opsBefore {
		t.Fatalf("operations = %d, want the unchanged %d", got, opsBefore)
	}
}

// TestViewVersionConflictIsNotBroadcast pins the conflict rule: a PATCH built on
// a stale version is refused with 409 view.version_conflict, nothing is
// broadcast, and the next accepted PATCH broadcasts the latest configuration.
func TestViewVersionConflictIsNotBroadcast(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, _ := newTable(t, h)
	token := h.token(tenantID, ownerID)
	viewID := h.createView(tableID, token, "协同视图")

	first := h.rest(http.MethodPatch, "/v1/views/"+viewID, map[string]any{
		"config": map[string]any{"row_height": "medium"},
	}, token)
	if first.status != http.StatusOK {
		t.Fatalf("first patch: %d %s", first.status, first.raw)
	}
	staleVersion := first.number("version")

	// A second patch moves the version the first one returned into the past.
	watcher := h.dial(tableID, token)
	watcher.hello(wait)
	accepted := h.rest(http.MethodPatch, "/v1/views/"+viewID, map[string]any{
		"version": staleVersion,
		"config":  map[string]any{"row_height": "tall"},
	}, token)
	if accepted.status != http.StatusOK {
		t.Fatalf("accepted patch: %d %s", accepted.status, accepted.raw)
	}
	f := watcher.waitFor(collab.FrameViewOp, wait)
	if got := f.number("version"); got != accepted.number("version") {
		t.Fatalf("broadcast version = %d, want %d", got, accepted.number("version"))
	}
	config := f.obj("config")
	if config["row_height"] != "tall" {
		t.Fatalf("broadcast config = %v, want the accepted configuration", config)
	}

	// The refused patch is observed by a connection that only asserts the
	// absence of a frame, so it is the one whose read deadline expires.
	quiet := h.dial(tableID, token)
	quiet.hello(wait)
	stale := h.rest(http.MethodPatch, "/v1/views/"+viewID, map[string]any{
		"version": staleVersion,
		"config":  map[string]any{"row_height": "short"},
	}, token)
	if stale.status != http.StatusConflict {
		t.Fatalf("stale patch = %d %s, want 409", stale.status, stale.raw)
	}
	if got := stale.errorCode(); got != "view.version_conflict" {
		t.Fatalf("stale patch code = %q, want view.version_conflict", got)
	}
	if got := quiet.viewFrames(collab.FrameViewOp, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("a refused patch broadcast %d frames", len(got))
	}
}

// TestViewDeleteBroadcastsViewDeleted pins the deletion frame: every subscriber
// of the table learns that the view is gone, with the version the view had when
// it was deleted, and the record sequence does not move.
func TestViewDeleteBroadcastsViewDeleted(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, _ := newTable(t, h)
	token := h.token(tenantID, ownerID)
	viewID := h.createView(tableID, token, "临时视图")
	kept := h.createView(tableID, token, "保留视图")
	seqBefore := h.tableSeq(tableID)

	alice := h.dial(tableID, token)
	alice.hello(wait)
	bob := h.dial(tableID, token)
	bob.hello(wait)

	if res := h.rest(http.MethodDelete, "/v1/views/"+viewID, nil, token); res.status != http.StatusNoContent {
		t.Fatalf("delete view: %d %s", res.status, res.raw)
	}
	for name, c := range map[string]*client{"alice": alice, "bob": bob} {
		f := c.waitFor(collab.FrameViewDeleted, wait)
		if got := f.str("view_id"); got != viewID {
			t.Fatalf("%s view_deleted view_id = %q, want %q", name, got, viewID)
		}
		if got := f.str("table_id"); got != tableID {
			t.Fatalf("%s view_deleted table_id = %q, want %q", name, got, tableID)
		}
		if got := f.number("version"); got < 1 {
			t.Fatalf("%s view_deleted version = %d, want the deleted version", name, got)
		}
		if got := f.str("actor_id"); got != ownerID {
			t.Fatalf("%s view_deleted actor_id = %q, want %q", name, got, ownerID)
		}
		if _, ok := f.body["config"]; ok {
			t.Fatalf("%s view_deleted must not carry a configuration: %v", name, f.body)
		}
	}

	if got := h.tableSeq(tableID); got != seqBefore {
		t.Fatalf("table seq = %d, want the unchanged %d", got, seqBefore)
	}
	// The surviving view is untouched.
	if res := h.rest(http.MethodGet, "/v1/views/"+kept, nil, token); res.status != http.StatusOK {
		t.Fatalf("kept view = %d %s", res.status, res.raw)
	}
}

// TestViewFramesRespectViewRead pins the visibility filter of D2.9: the frames
// of a view reach only the subscribers that may read that view. A member that
// may read the table but holds no view:read never sees the frame.
func TestViewFramesRespectViewRead(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, _ := newTable(t, h)
	token := h.token(tenantID, ownerID)
	appID := h.appOfTable(tableID)
	viewID := h.createView(tableID, token, "协同视图")

	reader := h.user(tenantID, "view-reader")
	h.bindViewRole(tenantID, ownerID, appID, tableID, reader, "view-reader-role", viewReadRole())
	outsider := h.user(tenantID, "table-only")
	h.bindViewRole(tenantID, ownerID, appID, tableID, outsider, "table-only-role", map[string][]string{
		"table":  {"read"},
		"record": {"read"},
	})

	member := h.dial(tableID, h.token(tenantID, reader))
	member.hello(wait)
	tableOnly := h.dial(tableID, h.token(tenantID, outsider))
	tableOnly.hello(wait)

	// The handshake of the table-only member succeeds on table:read, which is
	// exactly the gap the view filter closes.
	if res := h.rest(http.MethodPatch, "/v1/views/"+viewID, map[string]any{
		"config": map[string]any{"row_height": "tall"},
	}, token); res.status != http.StatusOK {
		t.Fatalf("patch view: %d %s", res.status, res.raw)
	}
	if f := member.waitFor(collab.FrameViewOp, wait); f.str("view_id") != viewID {
		t.Fatalf("member view_op = %v", f.body)
	}
	// Negative assertion last: the read deadline corrupts the connection.
	if got := tableOnly.viewFrames(collab.FrameViewOp, 500*time.Millisecond); len(got) != 0 {
		t.Fatalf("a subscriber without view:read received %d view frames", len(got))
	}
}

// TestRestrictedViewFramesOnlyReachSubjects pins the audience filter: a
// restricted view reaches its creator and the whitelisted principals, and stays
// invisible to a member that may read every view of the table.
func TestRestrictedViewFramesOnlyReachSubjects(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, _ := newTable(t, h)
	token := h.token(tenantID, ownerID)
	appID := h.appOfTable(tableID)
	viewID := h.createView(tableID, token, "敏感看板")

	inList := h.user(tenantID, "whitelisted")
	h.bindViewRole(tenantID, ownerID, appID, tableID, inList, "whitelisted-role", viewReadRole())
	outside := h.user(tenantID, "not-whitelisted")
	h.bindViewRole(tenantID, ownerID, appID, tableID, outside, "not-whitelisted-role", viewReadRole())

	// A group whitelist entry reaches its members and only them.
	group := h.group(tenantID, "设计组")
	h.addGroupMember(tenantID, group, inList)
	h.shareView(viewID, token, "restricted", map[string]any{"type": "group", "id": group})

	member := h.dial(tableID, h.token(tenantID, inList))
	member.hello(wait)
	stranger := h.dial(tableID, h.token(tenantID, outside))
	stranger.hello(wait)

	if res := h.rest(http.MethodPatch, "/v1/views/"+viewID, map[string]any{
		"config": map[string]any{"row_height": "medium"},
	}, token); res.status != http.StatusOK {
		t.Fatalf("patch restricted view: %d %s", res.status, res.raw)
	}
	if f := member.waitFor(collab.FrameViewOp, wait); f.str("view_id") != viewID {
		t.Fatalf("whitelisted member view_op = %v", f.body)
	}
	if got := stranger.viewFrames(collab.FrameViewOp, 500*time.Millisecond); len(got) != 0 {
		t.Fatalf("a member outside the whitelist received %d view frames", len(got))
	}
}

// TestViewFramesAreNotReplayedOnReconnect pins the catch-up semantics of D2.9:
// the channel never replays view operations, so a client that missed one pulls
// the view snapshot and replaces its local configuration with it. The record
// resume path is unaffected.
func TestViewFramesAreNotReplayedOnReconnect(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, _ := newTable(t, h)
	token := h.token(tenantID, ownerID)
	viewID := h.createView(tableID, token, "协同视图")

	before := h.rest(http.MethodGet, "/v1/views/"+viewID, nil, token)
	if before.status != http.StatusOK {
		t.Fatalf("get view: %d %s", before.status, before.raw)
	}
	baseVersion := before.number("version")

	// The client leaves, two configuration changes commit, the client returns.
	dropped := h.dial(tableID, token)
	dropped.hello(wait)
	dropped.closeNow()
	for _, height := range []string{"medium", "tall"} {
		if res := h.rest(http.MethodPatch, "/v1/views/"+viewID, map[string]any{
			"config": map[string]any{"row_height": height},
		}, token); res.status != http.StatusOK {
			t.Fatalf("patch view: %d %s", res.status, res.raw)
		}
	}

	returned := h.dial(tableID, token)
	hello := returned.hello(wait)
	returned.send(map[string]any{"type": "resume", "since": hello.number("seq")})
	if got := returned.viewFrames(collab.FrameViewOp, 500*time.Millisecond); len(got) != 0 {
		t.Fatalf("the channel replayed %d view operations", len(got))
	}

	snapshot := h.rest(http.MethodGet, "/v1/views/"+viewID, nil, token)
	if snapshot.status != http.StatusOK {
		t.Fatalf("get view: %d %s", snapshot.status, snapshot.raw)
	}
	if got := snapshot.number("version"); got <= baseVersion {
		t.Fatalf("snapshot version = %d, want newer than %d", got, baseVersion)
	}
	config, _ := snapshot.body["config"].(map[string]any)
	if config["row_height"] != "tall" {
		t.Fatalf("snapshot config = %v, want the latest configuration", config)
	}
}

// TestFormSectionWriteBroadcastsViewOp pins that the form endpoint is another
// door into the same version space: a committed form section write publishes the
// whole configuration, form section included.
func TestFormSectionWriteBroadcastsViewOp(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	token := h.token(tenantID, ownerID)
	created := h.rest(http.MethodPost, "/v1/tables/"+tableID+"/views", map[string]any{
		"name": "报名表", "type": "form",
		"config": map[string]any{"form": map[string]any{
			"title": "报名", "fields": []any{map[string]any{"field_id": title.ID}},
		}},
	}, token)
	if created.status != http.StatusCreated {
		t.Fatalf("create form view: %d %s", created.status, created.raw)
	}
	viewID := created.str("id")
	before := h.rest(http.MethodGet, "/v1/views/"+viewID, nil, token)
	if before.status != http.StatusOK {
		t.Fatalf("get form view: %d %s", before.status, before.raw)
	}
	wantVersion := before.number("version") + 1

	conn := h.dial(tableID, token)
	conn.hello(wait)
	patched := h.rest(http.MethodPatch, "/v1/views/"+viewID+"/form", map[string]any{
		"title":  "报名表",
		"fields": []any{map[string]any{"field_id": title.ID, "required": true}},
	}, token)
	if patched.status != http.StatusOK {
		t.Fatalf("patch form: %d %s", patched.status, patched.raw)
	}
	f := conn.waitFor(collab.FrameViewOp, wait)
	if got := f.number("version"); got != wantVersion {
		t.Fatalf("broadcast version = %d, want %d", got, wantVersion)
	}
	form, _ := f.obj("config")["form"].(map[string]any)
	if form["title"] != "报名表" {
		t.Fatalf("broadcast config.form = %v, want the committed form section", f.obj("config")["form"])
	}
	entries, _ := form["fields"].([]any)
	if len(entries) != 1 {
		t.Fatalf("broadcast config.form.fields = %v", form["fields"])
	}
}
