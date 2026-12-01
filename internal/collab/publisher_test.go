package collab

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/records"
)

// unitAlert records the alerts raised by one service, so the tests that drive
// the broadcast machinery without a WebSocket connection can assert them.
type unitAlert struct {
	mu     sync.Mutex
	events []ports.AlertEvent
}

func (a *unitAlert) Emit(_ context.Context, ev ports.AlertEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, ev)
}

func (a *unitAlert) count(source string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, ev := range a.events {
		if ev.Source == source {
			n++
		}
	}
	return n
}

// newUnitService builds the broadcast side of the channel: no database, no
// listener and no connections, which is what lets a test drive the sequencer,
// the outbound queues and the publisher directly.
func newUnitService(alert ports.AlertSink) *Service {
	return &Service{
		log:      slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		alert:    alert,
		store:    &store{},
		hubs:     map[string]*tableHub{},
		sessions: map[string]*session{},
		ctx:      context.Background(),
		gapFlush: 50 * time.Millisecond,
	}
}

// queuedFrame decodes the frame at the head of one connection queue.
func queuedFrame(t *testing.T, sess *session) map[string]any {
	t.Helper()
	f, ok := sess.out.pop()
	if !ok {
		t.Fatal("the connection queue is empty")
	}
	var decoded map[string]any
	if err := json.Unmarshal(f.data, &decoded); err != nil {
		t.Fatalf("decode frame %q: %v", f.data, err)
	}
	return decoded
}

// TestPublishAlertsWhenTheTextUpdateCannotBeAttached pins the rule that a
// character update the broadcast cannot place on its own cell is reported, not
// silently dropped: the peers then only receive the rendered value, so they
// have to resync, and that has to be visible to an operator.
func TestPublishAlertsWhenTheTextUpdateCannotBeAttached(t *testing.T) {
	alerts := &unitAlert{}
	svc := newUnitService(alerts)
	sess := &session{id: "s1", tableID: "t1", out: newSendQueue(8, 1<<20)}
	svc.subscribe(sess)

	// The delta belongs to another cell than the committed event: the frame has
	// no place for it.
	ctx := withTextBroadcast(context.Background(), &textBroadcast{
		RecordID: "another-record", FieldID: "f1", Update: []byte{1, 2, 3},
	})
	err := svc.Publish(ctx, []records.Event{{
		TableID: "t1", Seq: 1, Kind: records.OpCellWrite, RecordID: "r1", FieldID: "f1", Value: "x",
	}})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := alerts.count("collab.text_crdt"); got != 1 {
		t.Fatalf("alerts = %d, want 1: a text update that could not be attached was dropped silently", got)
	}
	frame := queuedFrame(t, sess)
	if frame["type"] != FrameOpApplied {
		t.Fatalf("frame = %v, want op_applied", frame)
	}
	if _, ok := frame["text_update"]; ok {
		t.Fatalf("the update was attached to another cell: %v", frame)
	}
}

// TestFlushGapRearmsTheTimerAfterAPartialAdvance pins the gap timer: breaking a
// stalled sequence delivers what is buffered, but a sequence that is still
// missing afterwards must not disable the timer for the rest of the connection.
func TestFlushGapRearmsTheTimerAfterAPartialAdvance(t *testing.T) {
	alerts := &unitAlert{}
	svc := newUnitService(alerts)
	sess := &session{id: "s1", tableID: "t1", out: newSendQueue(8, 1<<20)}
	svc.subscribe(sess)

	// 1 never arrives, 2 and 4 are buffered.
	svc.submit("t1", 2, []byte("2"))
	svc.submit("t1", 4, []byte("4"))
	// The gap flush delivers 2 and stops before the hole at 3.
	waitForNext(t, svc, "t1", 3)

	// 3 stays lost: the next operation must still be delivered once the timer
	// fires again.
	svc.submit("t1", 5, []byte("5"))
	waitForQueued(t, sess, 2)
	var got []string
	for {
		f, ok := sess.out.pop()
		if !ok {
			break
		}
		got = append(got, string(f.data))
	}
	if len(got) != 3 || got[0] != "2" || got[1] != "4" || got[2] != "5" {
		t.Fatalf("delivered %v, want [2 4 5]: the gap timer was not re-armed", got)
	}
}

// waitForNext polls the sequencer of one table until it reaches want.
func waitForNext(t *testing.T, svc *Service, tableID string, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h := svc.hubOf(tableID)
		if h != nil {
			h.mu.Lock()
			got := h.next
			h.mu.Unlock()
			if got == want {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("hub %q did not reach sequence %d", tableID, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitForQueued waits until one connection queue holds at least want frames.
func waitForQueued(t *testing.T, sess *session, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if sess.out.len() >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("queue holds %d frames, want %d", sess.out.len(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
