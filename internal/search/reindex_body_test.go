package search_test

import (
	"net/http"
	"testing"
)

// TestReindexRequiresABody pins the decoding policy of the administrative
// rebuild. The endpoint names its tenant in the body, so an absent body is a
// malformed request (httpx.Decode); the optional-body entry (DecodeOptional)
// is reserved for endpoints whose body really is optional, per
// docs/agents/http-layer.md §4.
func TestReindexRequiresABody(t *testing.T) {
	h := newHarness(t)
	res := h.do(apiRequest{method: http.MethodPost, path: "/v1/admin/search:reindex",
		user: h.admin, scopes: "platform_admin"})
	if res.status != http.StatusUnprocessableEntity || res.code() != "validation.invalid" {
		t.Fatalf("reindex without a body = %d %s, want 422 validation.invalid", res.status, res.raw)
	}
	if jobs := h.pendingReindexJobs(); jobs != 0 {
		t.Fatalf("a bodyless request queued %d rebuild job(s)", jobs)
	}
}
