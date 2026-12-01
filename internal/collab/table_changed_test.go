package collab

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/records"
)

// TestTableChangedSummaryReachesEverySubscriber pins the bulk-write summary
// frame: the record slice publishes one records.TableChangedEvent after a
// committed restore and every subscriber of the table receives it as one
// table_changed frame, without touching the operation sequencer.
func TestTableChangedSummaryReachesEverySubscriber(t *testing.T) {
	svc := newTestService(t)
	alice := newTestSession(svc, "s1", "t1", "u1", 0)
	bob := newTestSession(svc, "s2", "t1", "u2", 0)
	svc.subscribe(alice)
	svc.subscribe(bob)
	defer svc.unsubscribe(alice)
	defer svc.unsubscribe(bob)

	at := time.Date(2025, 5, 1, 9, 0, 0, 0, time.UTC)
	err := svc.PublishTableChanged(t.Context(), records.TableChangedEvent{
		TableID: "t1", Reason: records.RestoreReason, RecordsChanged: 10,
		SeqFrom: 41, SeqTo: 50, ActorID: "u3", At: at,
	})
	if err != nil {
		t.Fatalf("publish summary: %v", err)
	}
	for _, sess := range []*session{alice, bob} {
		frame, ok := sess.out.pop()
		if !ok {
			t.Fatalf("subscriber %s received no frame", sess.id)
		}
		var decoded map[string]any
		if err := json.Unmarshal(frame.data, &decoded); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		if decoded["type"] != FrameTableChanged {
			t.Fatalf("frame type = %v, want %s", decoded["type"], FrameTableChanged)
		}
		if decoded["table_id"] != "t1" || decoded["reason"] != records.RestoreReason {
			t.Fatalf("frame = %s", frame.data)
		}
		if decoded["records_changed"] != float64(10) || decoded["seq_from"] != float64(41) || decoded["seq_to"] != float64(50) {
			t.Fatalf("frame counts = %s", frame.data)
		}
	}
	// The summary is not an operation: the sequencer keeps waiting for seq 1.
	if err := svc.submit("t1", 1, []byte("op")); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got := alice.out.len(); got != 1 {
		t.Fatalf("summary advanced the sequencer: queued %d", got)
	}
}
