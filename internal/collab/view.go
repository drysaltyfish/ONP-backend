package collab

import (
	"context"
	"time"
)

// The view configuration channel of spec D2.9/D5.6 (ticket 12). It shares the
// connection, the inbound limits and the outbound queue with the record frames,
// but it is a second, independent ordering space: a view change carries
// views.version and never a table sequence, never an operations row, and never
// advances a resume cursor. The catch-up semantics is snapshot consistency: a
// client that missed a frame pulls GET /v1/views/{id} and replaces its local
// configuration with it, and the server never replays view events.

// Frame types of the view configuration channel.
const (
	// FrameViewOp announces the whole configuration of a view after a committed
	// configuration write.
	FrameViewOp = "view_op"
	// FrameViewDeleted announces that a view was deleted.
	FrameViewDeleted = "view_deleted"
)

// ViewEvent kinds of the channel input.
const (
	// ViewEventOp is a committed configuration change.
	ViewEventOp = "op"
	// ViewEventDeleted is a committed deletion.
	ViewEventDeleted = "deleted"
)

// viewOpFrame is the wire form of a committed configuration change. Config is
// the whole stored configuration, never a diff, so a client replaces its local
// copy with it.
type viewOpFrame struct {
	Type    string    `json:"type"`
	ViewID  string    `json:"view_id"`
	TableID string    `json:"table_id"`
	Version int       `json:"version"`
	Config  any       `json:"config"`
	ActorID string    `json:"actor_id"`
	At      time.Time `json:"at"`
}

// viewDeletedFrame is the wire form of a committed view deletion. It carries no
// configuration: the client only drops the view it holds.
type viewDeletedFrame struct {
	Type    string    `json:"type"`
	ViewID  string    `json:"view_id"`
	TableID string    `json:"table_id"`
	Version int       `json:"version"`
	ActorID string    `json:"actor_id"`
	At      time.Time `json:"at"`
}

// ViewAudience is the plain-data visibility of one view as of the commit that
// published it (spec D2.5/D2.9). The channel filters the frames with this
// snapshot instead of loading the view, which is what makes the filter work for
// a deletion frame and for the interval before the next read.
type ViewAudience struct {
	Visibility string
	CreatedBy  string
	Users      []string
	Groups     []string
}

// ViewEvent is one committed change of a view configuration, as the view slice
// hands it to the channel through the composition root.
type ViewEvent struct {
	// Kind is ViewEventOp or ViewEventDeleted.
	Kind    string
	ViewID  string
	TableID string
	// Version is views.version after the commit; a deletion carries the version
	// the view had when it was deleted.
	Version int
	Config  any
	ActorID string
	At      time.Time
	// Audience is the visibility of the view as of the commit.
	Audience ViewAudience
}

// ViewAccess decides whether one connection may receive the frames of one view.
// A nil function disables the filter and delivers every frame to every
// subscriber of the table, which is only meaningful for a test or a tool that
// has no view slice; the composition root always installs the view:read
// decision.
type ViewAccess func(ctx context.Context, tenantID, userID string, ev ViewEvent) bool

// SetViewAccess installs the visibility filter after construction: the
// composition root builds the view slice before the channel.
func (s *Service) SetViewAccess(access ViewAccess) { s.viewAccess = access }

// PublishViewEvent implements the view slice's EventSink through the
// composition root: it fans one committed view change out to the subscribers of
// its table that may read the view.
func (s *Service) PublishViewEvent(_ context.Context, ev ViewEvent) error {
	data, err := encode(s.viewFrameOf(ev))
	if err != nil {
		return err
	}
	s.broadcastView(ev, data)
	return nil
}

// viewFrameOf renders one committed view change as its protocol frame.
func (s *Service) viewFrameOf(ev ViewEvent) any {
	if ev.Kind == ViewEventDeleted {
		return viewDeletedFrame{
			Type: FrameViewDeleted, ViewID: ev.ViewID, TableID: ev.TableID,
			Version: ev.Version, ActorID: ev.ActorID, At: ev.At,
		}
	}
	return viewOpFrame{
		Type: FrameViewOp, ViewID: ev.ViewID, TableID: ev.TableID,
		Version: ev.Version, Config: ev.Config, ActorID: ev.ActorID, At: ev.At,
	}
}

// broadcastView delivers one view frame to the subscribers of its table that
// may read the view.
//
// The frame is a transient delivery, not a committed operation: it does not
// touch the sequencer and it is droppable under backpressure, because the
// catch-up path of the channel is the view snapshot, not a replay. A subscriber
// that misses it therefore loses nothing but a hint.
func (s *Service) broadcastView(ev ViewEvent, data []byte) {
	h := s.hubOf(ev.TableID)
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
		if s.viewAccess != nil && !s.viewAccess(sess.ctx, sess.tenantID, sess.userID, ev) {
			continue
		}
		sess.pushTransient(data)
	}
}
