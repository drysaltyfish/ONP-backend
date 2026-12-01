package crdt_test

import (
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/crdt"
)

// benchDocSize is the document size of the merge target in spec 7.3: a ten
// thousand character text cell.
const benchDocSize = 10000

// BenchmarkCRDTMerge is the merge target of spec 7.3: one remote update applied
// to a ten thousand character document stays under 5 ms at p95. The document is
// rebuilt from its snapshot on every iteration because that is the shape of a
// server merge - load the stored state, integrate the inbound update, render -
// while the timer only covers the integration of the update itself.
func BenchmarkCRDTMerge(b *testing.B) {
	server := crdt.New(serverID)
	defer server.Destroy()
	server.Append(strings.Repeat("o", benchDocSize))
	state := server.State()

	// The peer holds the same baseline; its local edit is the update the server
	// has to merge.
	peer := crdt.New(aliceID)
	defer peer.Destroy()
	if err := peer.ApplyUpdate(state); err != nil {
		b.Fatalf("peer baseline: %v", err)
	}
	peer.Insert(benchDocSize/2, "|remote edit|")
	update := peer.State()
	if len(update) == 0 {
		b.Fatal("the peer update is empty")
	}

	want := benchDocSize + len("|remote edit|")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		local, err := crdt.Open(serverID, state)
		if err != nil {
			b.Fatalf("open document: %v", err)
		}
		b.StartTimer()
		err = local.ApplyUpdate(update)
		b.StopTimer()
		if err != nil {
			local.Destroy()
			b.Fatalf("merge: %v", err)
		}
		if got := local.Len(); got != want {
			local.Destroy()
			b.Fatalf("merged length = %d, want %d", got, want)
		}
		local.Destroy()
	}
}
