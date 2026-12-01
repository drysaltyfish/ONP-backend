package crdt_test

import (
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/crdt"
)

// Client IDs of the simulated peers. Tests use explicit IDs so the merge order
// is reproducible; production documents generate one.
const (
	serverID uint64 = 7
	aliceID  uint64 = 3
	bobID    uint64 = 5
)

// mustOpen builds one peer from a full document state.
func mustOpen(t *testing.T, clientID uint64, state []byte) *crdt.Doc {
	t.Helper()
	doc, err := crdt.Open(clientID, state)
	if err != nil {
		t.Fatalf("open document: %v", err)
	}
	return doc
}

// seed builds the document the server starts from, plus the state a client
// receives from a text_snapshot.
func seed(t *testing.T, text string) (*crdt.Doc, []byte) {
	t.Helper()
	doc := crdt.New(serverID)
	doc.Insert(0, text)
	return doc, doc.State()
}

// diffSince reports the update one peer produced after the given state vector.
func diffSince(t *testing.T, doc *crdt.Doc, stateVector []byte) []byte {
	t.Helper()
	update, err := doc.Diff(stateVector)
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	return update
}

// applyTo integrates one update and fails the test on a rejected update.
func applyTo(t *testing.T, doc *crdt.Doc, update []byte) {
	t.Helper()
	if err := doc.ApplyUpdate(update); err != nil {
		t.Fatalf("apply update: %v", err)
	}
}

func TestConcurrentInsertsAtDifferentPositionsKeepBothEdits(t *testing.T) {
	server, state := seed(t, "abc")
	alice, bob := mustOpen(t, aliceID, state), mustOpen(t, bobID, state)
	before := server.StateVector()

	alice.Insert(1, "X") // aXbc
	bob.Insert(3, "Y")   // abcY

	fromAlice := diffSince(t, alice, before)
	fromBob := diffSince(t, bob, before)

	applyTo(t, server, fromAlice)
	applyTo(t, server, fromBob)
	applyTo(t, bob, fromAlice)
	applyTo(t, alice, fromBob)

	if got := server.Text(); got != "aXbcY" {
		t.Fatalf("server text = %q, want aXbcY", got)
	}
	if alice.Text() != server.Text() || bob.Text() != server.Text() {
		t.Fatalf("peers did not converge: server=%q alice=%q bob=%q", server.Text(), alice.Text(), bob.Text())
	}
}

func TestConcurrentInsertsAtTheSamePositionConverge(t *testing.T) {
	server, state := seed(t, "abc")
	alice, bob := mustOpen(t, aliceID, state), mustOpen(t, bobID, state)
	before := server.StateVector()

	alice.Insert(1, "A")
	bob.Insert(1, "B")
	fromAlice := diffSince(t, alice, before)
	fromBob := diffSince(t, bob, before)

	// The resolve must not depend on arrival order: the same two updates, in
	// both orders, on two replicas of the same starting state.
	one := mustOpen(t, 11, state)
	applyTo(t, one, fromAlice)
	applyTo(t, one, fromBob)
	two := mustOpen(t, 12, state)
	applyTo(t, two, fromBob)
	applyTo(t, two, fromAlice)
	if one.Text() != two.Text() {
		t.Fatalf("same-position inserts are order dependent: %q vs %q", one.Text(), two.Text())
	}
	if len(one.Text()) != 5 {
		t.Fatalf("text = %q, want both characters kept", one.Text())
	}

	// Neither edit is dropped and both live peers reach the same text.
	applyTo(t, alice, fromBob)
	applyTo(t, bob, fromAlice)
	if alice.Text() != bob.Text() || alice.Text() != one.Text() {
		t.Fatalf("concurrent peers did not converge: alice=%q bob=%q", alice.Text(), bob.Text())
	}
	if !strings.Contains(one.Text(), "A") || !strings.Contains(one.Text(), "B") {
		t.Fatalf("text = %q, want both edits", one.Text())
	}
}

func TestDiffSendsOnlyWhatThePeerIsMissing(t *testing.T) {
	server, state := seed(t, "hello")
	behind := mustOpen(t, bobID, state)

	server.Insert(5, " world")
	update := diffSince(t, server, behind.StateVector())
	if len(update) == 0 {
		t.Fatal("diff is empty, the peer would never receive the insert")
	}
	applyTo(t, behind, update)
	if behind.Text() != "hello world" {
		t.Fatalf("peer text = %q", behind.Text())
	}
	// A peer that is up to date receives nothing that changes it: the encoded
	// update carries only an empty struct and delete set.
	before := behind.Text()
	applyTo(t, behind, diffSince(t, server, behind.StateVector()))
	if behind.Text() != before {
		t.Fatalf("an up-to-date peer was changed: %q -> %q", before, behind.Text())
	}
}

func TestSnapshotRoundTripsTheDocument(t *testing.T) {
	server, _ := seed(t, "abcd")
	server.Insert(2, "XY")

	reopened := mustOpen(t, 21, server.State())
	if reopened.Text() != server.Text() {
		t.Fatalf("reopened text = %q, want %q", reopened.Text(), server.Text())
	}
	// The reopened document is complete: the rest of the server state changes
	// nothing in it.
	applyTo(t, reopened, diffSince(t, server, reopened.StateVector()))
	if reopened.Text() != server.Text() {
		t.Fatalf("reopened text = %q after applying the server diff, want %q", reopened.Text(), server.Text())
	}
}

func TestDeletesSurviveAConcurrentInsertElsewhere(t *testing.T) {
	server, state := seed(t, "abcdef")
	alice, bob := mustOpen(t, aliceID, state), mustOpen(t, bobID, state)
	before := server.StateVector()

	alice.Delete(1, 2) // adef
	bob.Insert(6, "Z") // abcdefZ

	applyTo(t, server, diffSince(t, alice, before))
	applyTo(t, server, diffSince(t, bob, before))
	if got := server.Text(); got != "adefZ" {
		t.Fatalf("text = %q, want adefZ", got)
	}
}

func TestInvalidUpdateIsRejected(t *testing.T) {
	doc := crdt.New(serverID)
	doc.Insert(0, "abc")
	if err := doc.ApplyUpdate([]byte{0xff, 0xff, 0x01}); err == nil {
		t.Fatal("a garbage update was accepted")
	}
	if doc.Text() != "abc" {
		t.Fatalf("text = %q after a rejected update", doc.Text())
	}
}

func TestReplaceRewritesTheDocument(t *testing.T) {
	doc := crdt.New(serverID)
	doc.Insert(0, "old")
	doc.Replace("new text")
	if got := doc.Text(); got != "new text" {
		t.Fatalf("text = %q", got)
	}
	if doc.Len() != len("new text") {
		t.Fatalf("len = %d", doc.Len())
	}
}

func TestShouldCompactAtTheDocumentedThresholds(t *testing.T) {
	if crdt.ShouldCompact(crdt.DefaultCompactUpdates-1, 0) {
		t.Fatal("compacted below the update threshold")
	}
	if !crdt.ShouldCompact(crdt.DefaultCompactUpdates, 0) {
		t.Fatal("did not compact at the update threshold")
	}
	if !crdt.ShouldCompact(0, crdt.DefaultCompactBytes) {
		t.Fatal("did not compact at the byte threshold")
	}
	if crdt.ShouldCompact(0, crdt.DefaultCompactBytes-1) {
		t.Fatal("compacted below the byte threshold")
	}
}
