package collab

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/records"
)

// FrameTableChanged announces the effect of a bulk write. A bulk write (import,
// table-level restore) suppresses its per-cell operations, so a subscriber never
// sees them one by one; it learns that the table moved through one summary frame
// and refreshes the rows it shows. The frame carries no sequence of its own: it
// is a transient delivery and never advances a resume cursor.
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
	s.broadcastTransient(ev.TableID, data)
	return nil
}

// broadcastTransient forwards one frame that is not part of the operation
// stream to every subscriber of a table. It does not touch the sequencer, so a
// summary can never be mistaken for a committed operation.
func (s *Service) broadcastTransient(tableID string, data []byte) {
	h := s.hubOf(tableID)
	if h == nil {
		return
	}
	h.mu.Lock()
	subs := make([]*session, 0, len(h.subs))
	for _, sess := range h.subs {
		subs = append(subs, sess)
	}
	h.mu.Unlock()
	for _, sess := range subs {
		sess.pushTransient(data)
	}
}
