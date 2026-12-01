package collab

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/records"
)

// FrameTableChanged announces the effect of a bulk write. A bulk write (import,
// table-level restore) suppresses its per-cell operations, so a subscriber never
// sees them one by one; it learns that the table moved through one summary frame
// and refreshes the rows it shows.
//
// The frame stands for the whole suppressed range: delivering it also moves the
// table delivery cursor to seq_to, so the next committed operation is not
// mistaken for a hole in the stream. Without that jump every bulk write would
// make the next ordinary write look like a lost broadcast.
const FrameTableChanged = "table_changed"

// tableChangedFrame is the wire form of the summary frame.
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

// PublishTableChanged implements records.SummaryPublisher: it fans the summary
// of one committed bulk write out to the subscribers of its table.
func (s *Service) PublishTableChanged(_ context.Context, ev records.TableChangedEvent) error {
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
// in [next, seqTo] and moves the delivery cursor past them. The cursor jump is
// what keeps the suppressed range from looking like a broadcast gap: the frame
// is the delivery of that range, so the next committed operation follows it
// immediately instead of waiting out the gap timer and alerting.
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
