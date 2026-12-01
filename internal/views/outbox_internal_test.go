package views

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"
)

// recordingSink keeps every delivered change in order.
type recordingSink struct{ ch chan ViewEvent }

func (s *recordingSink) PublishViewEvent(_ context.Context, ev ViewEvent) error {
	s.ch <- ev
	return nil
}

// TestViewOutboxIsBoundedAndKeepsOrder pins the handoff itself: the pending set
// is bounded, a change beyond the bound is dropped and counted instead of
// blocking the writer, and the delivery keeps commit order.
func TestViewOutboxIsBoundedAndKeepsOrder(t *testing.T) {
	var outbox viewOutbox
	for i := 0; i < viewOutboxDepth; i++ {
		if !outbox.push(nil, ViewEvent{ViewID: fmt.Sprintf("v%03d", i)}) {
			t.Fatalf("push %d was refused below the bound", i)
		}
	}
	if outbox.push(nil, ViewEvent{ViewID: "overflow"}) {
		t.Fatalf("the outbox accepted a change beyond its %d bounds", viewOutboxDepth)
	}
	stats := outbox.stats()
	if stats.Dropped != 1 || stats.Enqueued != viewOutboxDepth || stats.MaxDepth != viewOutboxDepth {
		t.Fatalf("stats = %+v, want one drop and depth %d", stats, viewOutboxDepth)
	}
	for i := 0; i < viewOutboxDepth; i++ {
		job, ok := outbox.pop()
		if !ok {
			t.Fatalf("pop %d: the outbox ran out of changes", i)
		}
		if want := fmt.Sprintf("v%03d", i); job.ev.ViewID != want {
			t.Fatalf("pop %d = %q, want %q (commit order)", i, job.ev.ViewID, want)
		}
	}
	if _, ok := outbox.pop(); ok {
		t.Fatal("the outbox delivered more changes than were pushed")
	}
}

// TestPublishViewDeliversOffTheCaller checks the handoff on the service seam:
// the call returns before the sink answers, and every change is still delivered
// in commit order with its age measured.
func TestPublishViewDeliversOffTheCaller(t *testing.T) {
	sink := &recordingSink{ch: make(chan ViewEvent, 4)}
	svc := &Service{sink: sink, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	// At is in the past so the measured age is well above the clock resolution
	// of the platform (a Windows wall clock ticks in milliseconds).
	now := time.Now().UTC().Add(-100 * time.Millisecond)
	svc.publishView(context.Background(), ViewEvent{ViewID: "a", At: now})
	svc.publishView(context.Background(), ViewEvent{ViewID: "b", At: now})
	for _, want := range []string{"a", "b"} {
		select {
		case ev := <-sink.ch:
			if ev.ViewID != want {
				t.Fatalf("delivered %q, want %q", ev.ViewID, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("the change %q was never delivered", want)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		stats := svc.ViewOutboxStats()
		if stats.Delivered == 2 && stats.Depth == 0 {
			if stats.MaxLag < 100*time.Millisecond {
				t.Fatalf("the delivery age was not measured: %+v", stats)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stats = %+v, want two deliveries", stats)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
