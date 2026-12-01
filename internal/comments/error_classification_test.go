package comments_test

import (
	"context"
	"net/http"
	"testing"
)

// hideComments makes every read of the comments table a database failure
// instead of a missing row: the failure mode of a broken deployment, and the
// only way to observe how the slice classifies an internal error. The table is
// restored when the test ends.
func hideComments(t *testing.T, h *harness) {
	t.Helper()
	if _, err := h.Pool.Exec(context.Background(),
		"ALTER TABLE comments RENAME TO comments_unavailable"); err != nil {
		t.Fatalf("hide comments table: %v", err)
	}
	t.Cleanup(func() {
		if _, err := h.Pool.Exec(context.Background(),
			"ALTER TABLE comments_unavailable RENAME TO comments"); err != nil {
			t.Errorf("restore comments table: %v", err)
		}
	})
}

// Update and Delete only fold the answers that mean "you cannot see it"
// (perm.denied, perm.row_forbidden, resource.not_found, comment.not_found) into
// the surface's single 404. Every other failure keeps its own classification:
// an unauthenticated mutation is still 401, and a database fault is 500
// internal.error instead of being reported as "the comment does not exist"
// (docs/agents/persistence.md §2: the db layer classifies, the slice re-raises).
func TestCommentMutationKeepsErrorClassification(t *testing.T) {
	h := newHarness(t)
	f := h.fixture()
	created := h.postComment(f, f.OwnerID, map[string]any{"body": "待改的评论"})
	if created.status != http.StatusCreated {
		t.Fatalf("seed comment = %d %s", created.status, created.raw)
	}
	id, _ := created.body["id"].(string)

	t.Run("unauthenticated stays 401", func(t *testing.T) {
		patch := h.do(http.MethodPatch, "/v1/comments/"+id, "", "", map[string]any{"body": "x"})
		if patch.status != http.StatusUnauthorized || patch.code() != "auth.token_missing" {
			t.Fatalf("unauthenticated update = %d %s, want 401 auth.token_missing", patch.status, patch.raw)
		}
		removed := h.do(http.MethodDelete, "/v1/comments/"+id, "", "", nil)
		if removed.status != http.StatusUnauthorized || removed.code() != "auth.token_missing" {
			t.Fatalf("unauthenticated delete = %d %s, want 401 auth.token_missing", removed.status, removed.raw)
		}
	})

	t.Run("invisible comment stays 404", func(t *testing.T) {
		patch := h.patchComment(f.TenantID, f.OwnerID, "cmt_missing", map[string]any{"body": "x"})
		if patch.status != http.StatusNotFound || patch.code() != "comment.not_found" {
			t.Fatalf("unknown comment update = %d %s, want 404 comment.not_found", patch.status, patch.raw)
		}
		removed := h.deleteComment(f.TenantID, f.OwnerID, "cmt_missing")
		if removed.status != http.StatusNotFound || removed.code() != "comment.not_found" {
			t.Fatalf("unknown comment delete = %d %s, want 404 comment.not_found", removed.status, removed.raw)
		}
	})

	t.Run("database failure stays 500", func(t *testing.T) {
		hideComments(t, h)
		patch := h.patchComment(f.TenantID, f.OwnerID, id, map[string]any{"body": "改不动"})
		if patch.status != http.StatusInternalServerError || patch.code() != "internal.error" {
			t.Fatalf("update under a database failure = %d %s, want 500 internal.error", patch.status, patch.raw)
		}
		removed := h.deleteComment(f.TenantID, f.OwnerID, id)
		if removed.status != http.StatusInternalServerError || removed.code() != "internal.error" {
			t.Fatalf("delete under a database failure = %d %s, want 500 internal.error", removed.status, removed.raw)
		}
	})
}
