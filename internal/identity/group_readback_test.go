package identity_test

import (
	"context"
	"net/http"
	"testing"
)

// dropRenamedGroupFunction deletes the row an UPDATE just renamed, so the
// read-back that follows the rename sees no group.
const dropRenamedGroupFunction = `
CREATE FUNCTION onp_drop_renamed_group() RETURNS trigger LANGUAGE plpgsql AS $fn$
BEGIN
	DELETE FROM groups WHERE id = NEW.id;
	RETURN NULL;
END
$fn$`

const installDropRenamedGroupTrigger = `CREATE TRIGGER onp_drop_renamed_group
	AFTER UPDATE OF name ON groups FOR EACH ROW EXECUTE FUNCTION onp_drop_renamed_group()`

// TestRenameGroupReportsAReadBackFailure pins the second read of a rename: the
// response is only serializable once the member count has been read back,
// because GroupForUpdate reports 0 for that column. A read-back failure must
// surface as an error; swallowing it turns a group with members into
// member_count=0 for the client.
func TestRenameGroupReportsAReadBackFailure(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	groupID := h.createGroup(admin, "Engineering")
	alice := h.createUser(admin, "alice", "alice@example.com", userPassword, nil).str("id")
	if got := h.post("/v1/groups/"+groupID+"/members", map[string]any{"user_ids": []string{alice}}, admin); got.status != http.StatusOK {
		t.Fatalf("add member = %d code = %s", got.status, got.code())
	}
	// Fault injection: the renamed row vanishes between the UPDATE and the
	// read-back, which is the only window RenameGroup masks today.
	if _, err := h.pool.Exec(context.Background(), dropRenamedGroupFunction); err != nil {
		t.Fatalf("install trigger function: %v", err)
	}
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), "DROP FUNCTION IF EXISTS onp_drop_renamed_group() CASCADE")
	})
	if _, err := h.pool.Exec(context.Background(), installDropRenamedGroupTrigger); err != nil {
		t.Fatalf("install trigger: %v", err)
	}

	res := h.patch("/v1/groups/"+groupID, map[string]any{"name": "Platform"}, admin)
	if res.status == http.StatusOK {
		t.Fatalf("rename reported success although the read-back found no group: %v", res.body)
	}
	if got := res.code(); got != "resource.not_found" {
		t.Fatalf("read-back failure = %d code = %s, want 404 resource.not_found", res.status, got)
	}
}
