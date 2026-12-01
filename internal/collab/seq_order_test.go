package collab_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/records"
)

// heldPublisher holds exactly one Publish call until the test releases it.
//
// It reproduces the post-commit window of the write path: the earlier write has
// committed (its table sequence is allocated while the table row lock is held),
// but its broadcast has not reached the hub yet. The broadcast runs after the
// commit and is therefore not ordered by that lock, so a later write can be
// committed and published first. The sequencer has to absorb that order; a
// direct answer to the initiator must not overtake it.
type heldPublisher struct {
	inner   records.Publisher
	held    chan struct{}
	release chan struct{}

	mu   sync.Mutex
	used bool
}

func (g *heldPublisher) Publish(ctx context.Context, events []records.Event, hints records.BroadcastHints) error {
	g.mu.Lock()
	first := !g.used
	if first {
		g.used = true
	}
	g.mu.Unlock()
	if first {
		close(g.held)
		<-g.release
	}
	return g.inner.Publish(ctx, events, hints)
}

// seqCollector reads one connection continuously in its own goroutine. The
// client cannot probe with a read timeout instead: a timed-out read leaves the
// WebSocket connection unusable for every later read.
type seqCollector struct {
	mu   sync.Mutex
	seqs []int64
}

func collectOpApplied(c *client, stop <-chan struct{}) *seqCollector {
	col := &seqCollector{}
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			f, err := c.next(wait)
			if err != nil {
				return
			}
			if f.str("type") != collab.FrameOpApplied {
				continue
			}
			col.mu.Lock()
			col.seqs = append(col.seqs, f.number("seq"))
			col.mu.Unlock()
		}
	}()
	return col
}

func (c *seqCollector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.seqs)
}

func (c *seqCollector) list() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]int64(nil), c.seqs...)
}

// TestSequenceStaysOrderedWhenALaterPublishOvertakesAnEarlierOne pins the
// ordering rule of the broadcast against the one legal interleaving of the
// write path that produces an out-of-order publication: the earlier operation
// commits first, the later one is published first. The hub buffers the later
// sequence until its predecessor arrives, and no other delivery path may answer
// the initiator ahead of that buffer: an answer sent directly would carry the
// later sequence twice and ahead of the earlier one.
func TestSequenceStaysOrderedWhenALaterPublishOvertakesAnEarlierOne(t *testing.T) {
	h := newHarnessWith(t, harnessOptions{gapFlush: time.Minute})
	tenantID, ownerID, tableID, recordID, amount := newNumberTable(t, h)
	token := h.token(tenantID, ownerID)
	alice := h.dial(tableID, token)
	alice.hello(wait)
	bob := h.dial(tableID, token)
	bob.hello(wait)
	base := h.tableSeq(tableID)

	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	col := collectOpApplied(bob, stop)

	held := &heldPublisher{inner: h.collab, held: make(chan struct{}), release: make(chan struct{})}
	h.records.BindPublisher(held)
	var once sync.Once
	release := func() { once.Do(func() { close(held.release) }) }
	// A failed assertion below must not leave the held broadcast blocking the
	// write path while the harness shuts down.
	t.Cleanup(release)

	// The alice write commits base+1; its broadcast is held back before the hub
	// sees it.
	alice.send(map[string]any{
		"type": "op", "id": "a1", "record_id": recordID, "field_id": amount.ID,
		"base_version": 1, "value": "1",
	})
	select {
	case <-held.held:
	case <-time.After(wait):
		t.Fatalf("the first broadcast never reached the publisher")
	}

	// The bob write commits base+2 while base+1 is still unpublished, and its
	// broadcast overtakes the held one.
	bob.send(map[string]any{
		"type": "op", "id": "b1", "record_id": recordID, "field_id": amount.ID,
		"base_version": 1, "value": "2",
	})
	deadline := time.Now().Add(wait)
	for h.tableSeq(tableID) != base+2 {
		if !time.Now().Before(deadline) {
			t.Fatalf("the overtaking write never committed")
		}
		// The broadcast of that write has already returned (it was not held); the
		// answer to its initiator follows the commit immediately.
		time.Sleep(5 * time.Millisecond)
	}

	// Every answer to the bob write arrives while the earlier sequence is still
	// held; the sequencer must hold its frame back instead.
	time.Sleep(500 * time.Millisecond)
	early := col.count()
	release()

	// Both committed sequences are published as soon as the held broadcast is
	// released: exactly one frame each, in sequence order.
	deadline = time.Now().Add(wait)
	for col.count() < early+2 {
		if !time.Now().Before(deadline) {
			t.Fatalf("received %v, want the two committed sequences", col.list())
		}
		time.Sleep(5 * time.Millisecond)
	}
	// A duplicate that was emitted late still has to be counted.
	time.Sleep(200 * time.Millisecond)
	seqs := col.list()
	for i, seq := range seqs {
		if want := base + int64(i) + 1; seq != want {
			t.Fatalf("sequence %v at index %d, want %d: a sequence was delivered twice or ahead of its predecessor", seqs, i, want)
		}
	}
	if got := h.tableSeq(tableID); got != base+2 {
		t.Fatalf("table seq = %d, want %d", got, base+2)
	}
}
