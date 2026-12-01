package collab

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/records"
)

// FrameTableChanged announces that a bulk write replaced a range of table
// sequence. It is the one frame a bulk write (import, table-level restore)
// sends instead of replaying its suppressed operations: the client reloads the
// affected table and continues from seq_to.
//
// The frame is shared by every bulk write; the reason member says which one.
const FrameTableChanged = "table_changed"

// tableChangedFrame is the wire shape of FrameTableChanged.
type tableChangedFrame struct {
	Type           string    `json:"type"`
	TableID        string    `json:"table_id"`
	Reason         string    `json:"reason"`
	RecordsChanged int       `json:"records_changed"`
	SeqFrom        int64     `json:"seq_from"`
	SeqTo          int64     `json:"seq_to"`
	ActorID        string    `json:"actor_id"`
	At             time.Time `json:"at"`
}

// PublishTableChanged implements records.TableChangedPublisher: it delivers the
// summary frame of a committed bulk write to the subscribers of its table.
func (s *Service) PublishTableChanged(ctx context.Context, ev records.TableChanged) error {
	data, err := encode(tableChangedFrame{
		Type: FrameTableChanged, TableID: ev.TableID, Reason: ev.Reason,
		RecordsChanged: ev.RecordsChanged, SeqFrom: ev.SeqFrom, SeqTo: ev.SeqTo,
		ActorID: ev.ActorID, At: ev.At,
	})
	if err != nil {
		return err
	}
	return s.submitSummary(ev.TableID, ev.SeqTo, data)
}

// submitSummary delivers one frame that stands for every suppressed operation
// in [next, seqTo] and moves the delivery cursor past them. Without the jump
// the sequencer would see a hole the size of the bulk write and report a
// broadcast gap that never happened.
func (s *Service) submitSummary(tableID string, seqTo int64, data []byte) error {
	h := s.hubOf(tableID)
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) == 0 {
		return nil
	}
	if seqTo < h.next {
		// Every subscriber is already past the bulk write.
		return nil
	}
	h.next = seqTo
	err := s.deliverLocked(h, seqTo, data)
	h.next++
	for {
		next, ok := h.pending[h.next]
		if !ok {
			break
		}
		delete(h.pending, h.next)
		if e := s.deliverLocked(h, h.next, next); e != nil && err == nil {
			err = e
		}
		h.next++
	}
	s.stopTimerLocked(h)
	return err
}
