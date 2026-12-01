package io_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/bitnp/onp-backend/internal/testutil"
)

// TestTaskListsUseTheTableTenantNotTheCallerTenant pins the tenant口径 of the
// two task lists (ticket 20, item 2): both resolve the read scope of the table
// and page the tenant that scope reports.
//
// The case used to build its own chi router and fill reqctx by hand, which the
// test-harness contract forbids (docs/agents/test-harness.md §1). It now runs
// on testutil.NewStackWith and the production middleware chain. The platform
// administrator credential is the tenant session plus the platform scope,
// because the test bridge can only mint a tenant-scoped session; a real
// tenant-less administrator stops at the read scope (the 404 below), which is
// what keeps "the caller s own tenant" from becoming a second source for these
// lists.
func TestTaskListsUseTheTableTenantNotTheCallerTenant(t *testing.T) {
	h := newHarness(t)
	tableID := h.tableID()
	h.submit(tableID, map[string]any{"format": "csv"})
	jobOf(t, h.post(tableID, h.tenant.UserID, uploadRequest{file: csvOf("名称", "a")}))

	paths := []string{"/v1/tables/" + tableID + "/exports", "/v1/tables/" + tableID + "/imports"}
	for _, path := range paths {
		req, err := http.NewRequest(http.MethodGet, h.stack.Server.URL+path, nil)
		if err != nil {
			t.Fatalf("build %s: %v", path, err)
		}
		req.Header.Set(testutil.HeaderTenant, h.tenant.TenantID+":"+h.tenant.UserID)
		req.Header.Set(testutil.HeaderScopes, "platform_admin")
		res, err := h.stack.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body := readAll(t, res)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d %s, want 200", path, res.StatusCode, body)
		}
		var page struct {
			Total int              `json:"total"`
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			t.Fatalf("decode %s body %s: %v", path, body, err)
		}
		if page.Total != 1 || len(page.Items) != 1 {
			t.Fatalf("GET %s = total %d items %d, want the table tenant s one task (body %s)",
				path, page.Total, len(page.Items), body)
		}
	}

	// A tenant-less platform administrator cannot resolve the table at all: the
	// read scope is keyed on the caller s tenant, so the task list is a 404
	// instead of a tenant-less job query that would silently answer items: [].
	admin, err := h.stack.Runtime.Identity.Bootstrap(context.Background(),
		"task-list-root", "task-list-root@example.test", testutil.DefaultPassword)
	if err != nil {
		t.Fatalf("bootstrap the platform administrator: %v", err)
	}
	client := h.stack.LoginAs(admin.UserID)
	for _, path := range paths {
		res, err := client.Get(h.stack.Server.URL + path)
		if err != nil {
			t.Fatalf("GET %s as the platform administrator: %v", path, err)
		}
		body := readAll(t, res)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s as a tenant-less administrator = %d, want 404: %s", path, res.StatusCode, body)
		}
	}
}
