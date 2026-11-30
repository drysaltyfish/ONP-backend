package identity_test

import (
	"fmt"
	"net/http"
	"testing"
)

func TestGroupCRUDAndNameConflict(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")

	res := h.post("/v1/groups", map[string]any{"name": "Engineering"}, admin)
	if res.status != http.StatusCreated {
		t.Fatalf("create group = %d code = %s", res.status, res.code())
	}
	if got := res.number("member_count"); got != 0 {
		t.Fatalf("member_count = %v, want 0", got)
	}
	groupID := res.str("id")
	if dup := h.post("/v1/groups", map[string]any{"name": "engineering"}, admin); dup.status != http.StatusConflict || dup.code() != "group.name_conflict" {
		t.Fatalf("duplicate group = %d code = %s", dup.status, dup.code())
	}
	if renamed := h.patch("/v1/groups/"+groupID, map[string]any{"name": "Platform"}, admin); renamed.status != http.StatusOK || renamed.str("name") != "Platform" {
		t.Fatalf("rename group = %d body = %v", renamed.status, renamed.body)
	}
	h.createGroup(admin, "Release")
	if conflict := h.patch("/v1/groups/"+groupID, map[string]any{"name": "release"}, admin); conflict.status != http.StatusConflict {
		t.Fatalf("rename to existing = %d code = %s", conflict.status, conflict.code())
	}
	if del := h.delete("/v1/groups/"+groupID, nil, admin); del.status != http.StatusNoContent {
		t.Fatalf("delete group = %d code = %s", del.status, del.code())
	}
	if got := h.get("/v1/groups/"+groupID, admin); got.status != http.StatusNotFound {
		t.Fatalf("get deleted group = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/groups", map[string]any{"name": "x"}, h.login("acme-admin", tenantPassword)); got.status != http.StatusCreated {
		t.Fatalf("admin can still create groups = %d", got.status)
	}
}

func TestGroupMemberBatchIsAllOrNothing(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	groupID := h.createGroup(admin, "Engineering")
	alice := h.createUser(admin, "alice", "alice@example.com", userPassword, nil).str("id")
	bob := h.createUser(admin, "bob", "bob@example.com", userPassword, nil).str("id")
	carol := h.createUser(admin, "carol", "carol@example.com", userPassword, nil).str("id")
	if alice == "" || bob == "" || carol == "" {
		t.Fatalf("users not created")
	}

	res := h.post("/v1/groups/"+groupID+"/members", map[string]any{"user_ids": []string{alice, bob}}, admin)
	if res.status != http.StatusOK {
		t.Fatalf("add members = %d code = %s", res.status, res.code())
	}
	if succeeded, _ := res.body["succeeded"].(bool); !succeeded {
		t.Fatalf("succeeded = %v", res.body["succeeded"])
	}
	if got := res.number("applied"); got != 2 {
		t.Fatalf("applied = %v, want 2", got)
	}
	results, _ := res.body["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("results = %v", results)
	}

	// Adding the same users again is idempotent.
	again := h.post("/v1/groups/"+groupID+"/members", map[string]any{"user_ids": []string{alice}}, admin)
	if got := again.number("applied"); got != 0 {
		t.Fatalf("re-applied = %v, want 0", got)
	}
	if succeeded, _ := again.body["succeeded"].(bool); !succeeded {
		t.Fatal("idempotent add reported failure")
	}

	// One unknown member rolls the whole batch back.
	failed := h.post("/v1/groups/"+groupID+"/members", map[string]any{"user_ids": []string{carol, "01HZZZZZZZZZZZZZZZZZZZZZZZ"}}, admin)
	if failed.status != http.StatusOK {
		t.Fatalf("batch with unknown user = %d", failed.status)
	}
	if succeeded, _ := failed.body["succeeded"].(bool); succeeded {
		t.Fatalf("batch with unknown user reported success: %v", failed.body)
	}
	items, _ := failed.body["results"].([]any)
	if len(items) != 2 {
		t.Fatalf("results = %v", items)
	}
	bad, _ := items[1].(map[string]any)
	errObj, _ := bad["error"].(map[string]any)
	if errObj["code"] != "resource.not_found" {
		t.Fatalf("per-item error = %v", bad)
	}
	members := h.get("/v1/groups/"+groupID+"/members", admin)
	list, _ := members.body["items"].([]any)
	if len(list) != 2 {
		t.Fatalf("members after failed batch = %d, want 2 (carol must not be added)", len(list))
	}

	if got := h.delete("/v1/groups/"+groupID+"/members", map[string]any{"user_ids": []string{alice}}, admin); got.status != http.StatusNoContent {
		t.Fatalf("remove member = %d code = %s", got.status, got.code())
	}
	members = h.get("/v1/groups/"+groupID+"/members", admin)
	list, _ = members.body["items"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["username"] != "bob" {
		t.Fatalf("members after removal = %v", list)
	}

	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("01HZZZZZZZZZZZZZZZZZZZ%03d", i)
	}
	if got := h.post("/v1/groups/"+groupID+"/members", map[string]any{"user_ids": tooMany}, admin); got.status != http.StatusUnprocessableEntity {
		t.Fatalf("101 members = %d code = %s", got.status, got.code())
	}
	if got := h.post("/v1/groups/"+groupID+"/members", map[string]any{"user_ids": []string{}}, admin); got.status != http.StatusUnprocessableEntity {
		t.Fatalf("empty batch = %d code = %s", got.status, got.code())
	}
}

func TestGroupDeleteRemovesMembership(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	groupID := h.createGroup(admin, "Engineering")
	alice := h.createUser(admin, "alice", "alice@example.com", userPassword, nil).str("id")
	if got := h.post("/v1/groups/"+groupID+"/members", map[string]any{"user_ids": []string{alice}}, admin); got.status != http.StatusOK {
		t.Fatalf("add member = %d", got.status)
	}
	me := h.get("/v1/auth/me", h.login("alice", userPassword))
	groups, _ := me.body["groups"].([]any)
	if len(groups) != 1 {
		t.Fatalf("groups = %v", groups)
	}
	if got := h.delete("/v1/groups/"+groupID, nil, admin); got.status != http.StatusNoContent {
		t.Fatalf("delete group = %d", got.status)
	}
	me = h.get("/v1/auth/me", h.login("alice", userPassword))
	groups, _ = me.body["groups"].([]any)
	if len(groups) != 0 {
		t.Fatalf("groups after delete = %v, want []", groups)
	}
	if n := h.countRows("SELECT count(*) FROM group_members WHERE user_id=$1", alice); n != 0 {
		t.Fatalf("orphan memberships = %d", n)
	}
}
