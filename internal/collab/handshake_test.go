package collab_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/data"
)

// waitBudget sizes the window in which one asynchronous result — a frame on the
// socket, or a row the server writes just after it acknowledges — has to show
// up. It grows with the parallelism the default gate creates, so a busy machine
// cannot turn a late frame into a protocol failure. No assertion moves: only the
// deadline that used to be a flat 5s.
//
// The real premise of these tests is the gate's own load.
// `go test ./...` runs with the default -p = GOMAXPROCS, so up to GOMAXPROCS
// test binaries execute at once, and each of them starts its own PostgreSQL
// server (internal/testutil starts one per test binary) and migrates a fresh
// database per harness. This package's tests are already sequential — there is
// no t.Parallel anywhere in internal/collab — so the contention is strictly
// cross-process and serialising inside the package would change nothing.
// Measured on a 16-core box at b521874: this package alone takes 73.1s, inside
// the default `go test ./...` 196.0s (2.7x), and the gate report recorded these
// frame waits timing out where an otherwise idle run needs ~1.1s for them.
// A 5s × GOMAXPROCS budget was still not enough once: with another experiment
// running on the same box a single op_applied needed more than 80s (the same
// frame takes ~1.1s alone, so the tail is ~70x idle, not 2-3x). Hence base 10s —
// twice that measured tail — × GOMAXPROCS, so the budget tracks the number of
// PostgreSQL servers the gate has running at the same time.
//
// ONP_COLLAB_WAIT_TIMEOUT overrides it, for a machine slower than its core
// count suggests or for a hand-picked -p:
//
//	ONP_COLLAB_WAIT_TIMEOUT=2m go test ./internal/collab -count=1
//
// collabWaitFloor is the smallest frame budget any machine gets.
const collabWaitFloor = 2 * time.Minute

func waitBudget(base time.Duration) time.Duration {
	if raw := os.Getenv("ONP_COLLAB_WAIT_TIMEOUT"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil || parsed <= 0 {
			panic("ONP_COLLAB_WAIT_TIMEOUT must be a positive duration, got " + raw)
		}
		return parsed
	}
	concurrency := runtime.GOMAXPROCS(0)
	if concurrency < 1 {
		concurrency = 1
	}
	// A CI runner has two cores, so scaling by GOMAXPROCS alone gives 20s there:
	// slower disks, slower embedded-postgres start and -race all land inside the
	// same window. Floor the budget instead of scaling it down.
	if d := base * time.Duration(concurrency); d > collabWaitFloor {
		return d
	}
	return collabWaitFloor
}

// wait is the budget of one frame, or of one write that becomes observable.
var wait = waitBudget(10 * time.Second)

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
