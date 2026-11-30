package collab_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/data"
)

const wait = 5 * time.Second

// newTable builds a tenant, an owner, an application and one text field.
func newTable(t testing.TB, h *harness) (tenantID, ownerID, tableID string, title data.Field) {
	t.Helper()
	tenantID = h.tenant("acme")
	ownerID = h.user(tenantID, "owner")
	_, tableID = h.newApp(tenantID, ownerID, "app")
	title = h.fieldByName(tenantID, ownerID, tableID, "标题")
	return tenantID, ownerID, tableID, title
}

func TestHandshakeRejectsWithoutUpgrade(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, _ := newTable(t, h)
	stranger := h.user(tenantID, "stranger")

	otherTenant := h.tenant("other")
	otherUser := h.user(otherTenant, "owner")
	_, otherTable := h.newApp(otherTenant, otherUser, "other-app")

	deletedTenant := h.tenant("deleted")
	deletedUser := h.user(deletedTenant, "owner")
	_, deletedTable := h.newApp(deletedTenant, deletedUser, "deleted-app")
	if res := h.rest(http.MethodDelete, "/v1/tables/"+deletedTable, nil, h.token(deletedTenant, deletedUser)); res.status != http.StatusNoContent {
		t.Fatalf("delete table: %d %s", res.status, res.raw)
	}

	suspendedTenant := h.tenant("suspended")
	suspendedUser := h.user(suspendedTenant, "owner")
	_, suspendedTable := h.newApp(suspendedTenant, suspendedUser, "suspended-app")
	if _, err := h.pool.Exec(context.Background(),
		"UPDATE tenants SET status='suspended' WHERE id=$1", suspendedTenant); err != nil {
		t.Fatalf("suspend tenant: %v", err)
	}

	cases := []struct {
		name    string
		tableID string
		token   string
		status  int
		code    string
	}{
		{name: "no token", tableID: tableID, token: "", status: http.StatusForbidden, code: collab.CodeTokenMissing},
		{name: "bad token", tableID: tableID, token: "not-a-token", status: http.StatusForbidden, code: collab.CodeTokenInvalid},
		{name: "no table read", tableID: tableID, token: h.token(tenantID, stranger), status: http.StatusForbidden, code: "perm.denied"},
		{name: "suspended tenant", tableID: suspendedTable, token: h.token(suspendedTenant, suspendedUser), status: http.StatusForbidden, code: collab.CodeTenantSuspended},
		{name: "deleted table", tableID: deletedTable, token: h.token(deletedTenant, deletedUser), status: http.StatusForbidden, code: collab.CodeNotFound},
		{name: "cross tenant table", tableID: otherTable, token: h.token(tenantID, ownerID), status: http.StatusForbidden, code: collab.CodeNotFound},
		{name: "unknown table", tableID: "01JZZZZZZZZZZZZZZZZZZZZZZZ", token: h.token(tenantID, ownerID), status: http.StatusForbidden, code: collab.CodeNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := h.dialRaw(tc.tableID, tc.token)
			if err == nil {
				t.Fatalf("handshake succeeded; it must not upgrade")
			}
			rejected := &handshakeRejected{}
			if !errors.As(err, &rejected) {
				t.Fatalf("err = %v", err)
			}
			if rejected.status != tc.status {
				t.Fatalf("status = %d, want %d", rejected.status, tc.status)
			}
			if rejected.code != tc.code {
				t.Fatalf("code = %q, want %q (body %q)", rejected.code, tc.code, rejected.message)
			}
			if h.collab.Connections(tenantID) != 0 {
				t.Fatalf("connections = %d after a rejected handshake", h.collab.Connections(tenantID))
			}
		})
	}
}

func TestHelloCarriesTableSequence(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	h.createRecord(tableID, map[string]any{title.ID: "a"}, h.token(tenantID, ownerID))
	want := h.tableSeq(tableID)

	c := h.dial(tableID, h.token(tenantID, ownerID))
	hello := c.hello(wait)
	if hello.number("seq") != want {
		t.Fatalf("hello seq = %d, want %d", hello.number("seq"), want)
	}
	if hello.str("table_id") != tableID {
		t.Fatalf("hello table_id = %q", hello.str("table_id"))
	}
	if hello.number("heartbeat_seconds") != 20 {
		t.Fatalf("heartbeat = %d", hello.number("heartbeat_seconds"))
	}
	if h.collab.Connections(tenantID) != 1 {
		t.Fatalf("connections = %d", h.collab.Connections(tenantID))
	}
}

func TestUnknownFrameTypeKeepsTheConnection(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	recordID := h.createRecord(tableID, map[string]any{title.ID: "a"}, h.token(tenantID, ownerID))

	c := h.dial(tableID, h.token(tenantID, ownerID))
	c.hello(wait)
	c.send(map[string]any{"type": "nonsense"})
	rejected := c.waitFor(collab.FrameError, wait)
	if rejected.str("code") != collab.CodeValidation {
		t.Fatalf("error = %+v", rejected.body)
	}
	// The connection stays usable.
	c.send(map[string]any{"type": "op", "id": "late", "record_id": recordID, "field_id": title.ID, "base_version": 1, "value": "c"})
	applied := c.waitFor(collab.FrameOpApplied, wait)
	if applied.str("value") != "c" {
		t.Fatalf("op_applied = %+v", applied.body)
	}
}

func TestTwoClientsConvergeOnTheSameCell(t *testing.T) {
	h := newHarness(t)
	tenantID, ownerID, tableID, title := newTable(t, h)
	// A number field is not mergeable: last write wins (ADR-0002).
	amount := h.addField(tenantID, ownerID, tableID, data.FieldInput{Name: "数量", Type: "number"})
	recordID := h.createRecord(tableID, map[string]any{title.ID: "a", amount.ID: "1"}, h.token(tenantID, ownerID))
	token := h.token(tenantID, ownerID)

	alice := h.dial(tableID, token)
	alice.hello(wait)
	bob := h.dial(tableID, token)
	bob.hello(wait)

	alice.send(map[string]any{"type": "op", "id": "a1", "record_id": recordID, "field_id": amount.ID, "base_version": 1, "value": "7"})
	bob.send(map[string]any{"type": "op", "id": "b1", "record_id": recordID, "field_id": amount.ID, "base_version": 1, "value": "9"})

	aliceSeqs := map[int64]string{}
	for i := 0; i < 2; i++ {
		f := alice.waitFor(collab.FrameOpApplied, wait)
		aliceSeqs[f.number("seq")] = f.str("value")
	}
	bobSeqs := map[int64]string{}
	for i := 0; i < 2; i++ {
		f := bob.waitFor(collab.FrameOpApplied, wait)
		bobSeqs[f.number("seq")] = f.str("value")
	}
	if len(aliceSeqs) != 2 || len(bobSeqs) != 2 {
		t.Fatalf("alice saw %v, bob saw %v", aliceSeqs, bobSeqs)
	}
	for seq, value := range aliceSeqs {
		if bobSeqs[seq] != value {
			t.Fatalf("seq %d: alice %q, bob %q", seq, value, bobSeqs[seq])
		}
	}
	// Last writer wins: the final stored value is the value of the highest
	// sequence both clients agree on.
	last := h.recordData(recordID)[amount.ID]
	var highest int64
	for seq := range aliceSeqs {
		if seq > highest {
			highest = seq
		}
	}
	if aliceSeqs[highest] != last {
		t.Fatalf("final value %v is not the value of seq %d (%q)", last, highest, aliceSeqs[highest])
	}
	if h.recordVersion(recordID) != 3 {
		t.Fatalf("version = %d, want 3", h.recordVersion(recordID))
	}
}
