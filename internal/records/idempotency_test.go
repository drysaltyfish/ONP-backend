package records_test

import (
	"net/http"
	"testing"
)

func TestIdempotentCreateReplayDoesNotWriteAgain(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")

	body := map[string]any{"data": map[string]any{title.ID: "hello"}}
	headers := map[string]string{"Idempotency-Key": "create-1"}
	first := h.do(request{method: http.MethodPost, path: "/v1/tables/" + tableID + "/records",
		body: body, tenant: tenant, user: user, headers: headers})
	if first.status != http.StatusCreated {
		t.Fatalf("first status = %d body %s", first.status, first.raw)
	}
	second := h.do(request{method: http.MethodPost, path: "/v1/tables/" + tableID + "/records",
		body: body, tenant: tenant, user: user, headers: headers})
	if second.status != http.StatusCreated {
		t.Fatalf("replay status = %d body %s", second.status, second.raw)
	}
	if second.header.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("replay header missing: %v", second.header)
	}
	if second.str("id") != first.str("id") {
		t.Fatalf("replay returned a different record: %s vs %s", second.str("id"), first.str("id"))
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 1 {
		t.Fatalf("records = %d, want 1", got)
	}
	if table := h.tableRow(tableID); table.Seq != 1 || table.RecordCount != 1 {
		t.Fatalf("seq=%d count=%d, want 1/1", table.Seq, table.RecordCount)
	}
	if got := h.countRows("SELECT count(*) FROM operations WHERE table_id=$1", tableID); got != 1 {
		t.Fatalf("operations = %d, want 1", got)
	}
}

func TestIdempotentUpdateReplayDoesNotBumpVersion(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	record := h.mustCreate(tableID, map[string]any{title.ID: "a"}, tenant, user)

	body := map[string]any{"data": map[string]any{title.ID: "b"}, "version": 1}
	headers := map[string]string{"Idempotency-Key": "update-1"}
	path := "/v1/tables/" + tableID + "/records/" + record.str("id")
	first := h.do(request{method: http.MethodPatch, path: path, body: body, tenant: tenant, user: user, headers: headers})
	if first.status != http.StatusOK || first.number("version") != 2 {
		t.Fatalf("first status=%d version=%d body %s", first.status, first.number("version"), first.raw)
	}
	second := h.do(request{method: http.MethodPatch, path: path, body: body, tenant: tenant, user: user, headers: headers})
	if second.status != http.StatusOK || second.number("version") != 2 {
		t.Fatalf("replay status=%d version=%d body %s", second.status, second.number("version"), second.raw)
	}
	if table := h.tableRow(tableID); table.Seq != 2 {
		t.Fatalf("seq = %d, want 2 (create plus one update)", table.Seq)
	}
}

func TestIdempotencyKeyReuseWithDifferentBodyConflicts(t *testing.T) {
	h := newHarness(t)
	tenant := h.tenant("acme")
	user := h.user(tenant, "alice")
	_, tableID := h.newApp(tenant, user, "app")
	title := h.fieldByName(tenant, user, tableID, "标题")
	headers := map[string]string{"Idempotency-Key": "shared-1"}

	first := h.do(request{method: http.MethodPost, path: "/v1/tables/" + tableID + "/records",
		body: map[string]any{"data": map[string]any{title.ID: "a"}}, tenant: tenant, user: user, headers: headers})
	if first.status != http.StatusCreated {
		t.Fatalf("first status = %d body %s", first.status, first.raw)
	}
	second := h.do(request{method: http.MethodPost, path: "/v1/tables/" + tableID + "/records",
		body: map[string]any{"data": map[string]any{title.ID: "b"}}, tenant: tenant, user: user, headers: headers})
	if second.status != http.StatusConflict || second.code() != "idempotency.key_reused" {
		t.Fatalf("status=%d code=%q body %s", second.status, second.code(), second.raw)
	}
	if got := h.countRows("SELECT count(*) FROM records WHERE table_id=$1", tableID); got != 1 {
		t.Fatalf("records = %d, want 1", got)
	}
}
