package views

import (
	"context"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
)

// The view configuration channel of spec D2.9/D5.6 (ticket 12). A view is not a
// record: its configuration moves in its own version space (views.version) and
// a committed change is published as a hint to the clients that currently look
// at the table. Nothing here enters the record path: no table sequence, no
// operations row, no resume cursor.
//
// The collaboration channel owns the wire frame and the delivery; this package
// only names what changed and who was allowed to see the view when it changed.
// The EventSink seam keeps the direction of the dependency views -> collab out
// of the code: the composition root adapts the two sides (D1.2).

// ViewEventKind names what happened to one view.
type ViewEventKind string

const (
	// EventViewOp is a committed configuration change (PATCH or the form
	// section write).
	EventViewOp ViewEventKind = "op"
	// EventViewDeleted is a committed deletion.
	EventViewDeleted ViewEventKind = "deleted"
)

// Audience is the visibility of one view as of the commit that published it.
// The channel filters the frame with this snapshot instead of reloading the
// view, so the filter keeps working for a view that has just been deleted and
// for the interval between the commit and the next read.
type Audience struct {
	Visibility Visibility `json:"visibility"`
	// CreatedBy is the creator of a personal or restricted view; empty when the
	// view carries no creator.
	CreatedBy string `json:"created_by,omitempty"`
	// Users and Groups are the whitelist of a restricted view, split by kind so
	// a consumer never has to interpret a subject tuple.
	Users  []string `json:"users,omitempty"`
	Groups []string `json:"groups,omitempty"`
}

// WarningSubjectDeleted reports a whitelist entry of a restricted view whose
// principal no longer exists (D2.9). The view degrades to its surviving
// audience instead of failing the read; the warning names the entry so a client
// can repair it. The Warning.Field member carries the subject id, exactly as it
// carries a field id for a configuration member.
const WarningSubjectDeleted = "view.subject_deleted"

// ViewEvent is one committed change of a view configuration.
type ViewEvent struct {
	Kind    ViewEventKind
	ViewID  string
	TableID string
	// Version is views.version after the commit. It is the only ordering a view
	// has: a deletion carries the version the view had when it was deleted.
	Version int
	// Config is the whole stored configuration after the commit, never a diff:
	// the sections of the sharing and form tickets ride along because a client
	// replaces its local copy with it (ticket 12).
	Config  Config
	ActorID string
	At      time.Time
	// Audience is the visibility as of the commit.
	Audience Audience
}

// EventSink receives the committed view changes of the view service. The
// collaboration channel implements it through the composition root; the
// interface lives here so this package never imports collab.
type EventSink interface {
	PublishViewEvent(ctx context.Context, ev ViewEvent) error
}

// SetEventSink installs the published seam after construction. The composition
// root needs it because the view service is built before the collaboration
// channel; a nil sink (tests, tools) simply turns the channel off.
func (s *Service) SetEventSink(sink EventSink) { s.sink = sink }

// viewOutboxDepth bounds the committed view changes waiting for the channel.
// A change that does not fit is dropped and counted: the frame is a hint, the
// catch-up semantics of the channel is snapshot consistency, and a slow
// delivery must never stall a committed write.
const viewOutboxDepth = 256

const (
	// viewPublishTimeout bounds one delivery, so a stuck channel cannot hold the
	// drainer forever.
	viewPublishTimeout = 30 * time.Second
	// viewPublishLagAlert is the age of a committed change whose delivery is
	// reported: the configuration of a table takes milliseconds, not seconds.
	viewPublishLagAlert = 2 * time.Second
)

// ViewOutboxStats reports the delivery counters of the view configuration
// channel: how many changes were queued, delivered and dropped, the depth of
// the pending set and the age of the delivered changes (committed At to
// delivered). It is the metric an operator reads.
type ViewOutboxStats struct {
	Enqueued  int64
	Delivered int64
	Dropped   int64
	Depth     int
	MaxDepth  int
	LastLag   time.Duration
	MaxLag    time.Duration
}

// viewJob is one committed change together with the channel it was committed
// against. The sink is captured on the request thread, so the drainer never
// reads the service field another goroutine may be installing.
type viewJob struct {
	sink EventSink
	ev   ViewEvent
}

// viewOutbox is the bounded pending set of committed view changes and the
// handoff to its drainer: the request thread only enqueues, one goroutine
// publishes in commit order. The set is bounded and the drainer is started on
// demand, so the service needs no lifecycle of its own.
type viewOutbox struct {
	mu        sync.Mutex
	pending   []viewJob
	running   bool
	enqueued  int64
	delivered int64
	dropped   int64
	depth     int
	maxDepth  int
	lastLag   time.Duration
	maxLag    time.Duration
}

// push appends one committed change without blocking.
func (o *viewOutbox) push(sink EventSink, ev ViewEvent) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.pending) >= viewOutboxDepth {
		o.dropped++
		return false
	}
	o.pending = append(o.pending, viewJob{sink: sink, ev: ev})
	o.enqueued++
	o.depth = len(o.pending)
	if o.depth > o.maxDepth {
		o.maxDepth = o.depth
	}
	return true
}

// pop removes the oldest pending change.
func (o *viewOutbox) pop() (viewJob, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.pending) == 0 {
		o.depth = 0
		return viewJob{}, false
	}
	job := o.pending[0]
	o.pending = o.pending[1:]
	o.depth = len(o.pending)
	return job, true
}

// claim starts the drainer unless one is already running.
func (o *viewOutbox) claim() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.running {
		return false
	}
	o.running = true
	return true
}

// retire clears the running flag once the pending set is empty. It reports
// false when a change arrived meanwhile, so the drainer keeps going.
func (o *viewOutbox) retire() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.pending) > 0 {
		return false
	}
	o.running = false
	return true
}

// record folds one delivery into the counters.
func (o *viewOutbox) record(lag time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.delivered++
	o.lastLag = lag
	if lag > o.maxLag {
		o.maxLag = lag
	}
}

func (o *viewOutbox) stats() ViewOutboxStats {
	o.mu.Lock()
	defer o.mu.Unlock()
	return ViewOutboxStats{
		Enqueued: o.enqueued, Delivered: o.delivered, Dropped: o.dropped,
		Depth: o.depth, MaxDepth: o.maxDepth, LastLag: o.lastLag, MaxLag: o.maxLag,
	}
}

// ViewOutboxStats reports the delivery counters of the configuration channel.
func (s *Service) ViewOutboxStats() ViewOutboxStats { return s.outbox.stats() }

// publishView hands one committed change to the channel without waiting for the
// fan-out. A failure is logged and swallowed: the write is committed, and the
// catch-up semantics of the view channel is snapshot consistency, so the frame
// is only a hint that the client may also obtain by pulling GET
// /v1/views/{id}.
//
// The handoff is what decouples the latency of a configuration change from the
// number of subscribers: the delivery filters the frame per subscriber, and
// that costs queries. Running it here would make a PATCH cost 2 x subscribers x
// round trip before it can return. The per-subscriber check still uses the
// session of the subscriber, so a disconnected subscriber stops costing work
// immediately; the delivery as a whole is not cancelled by the request that
// committed it.
func (s *Service) publishView(ctx context.Context, ev ViewEvent) {
	if s.sink == nil {
		return
	}
	if !s.outbox.push(s.sink, ev) {
		s.log.WarnContext(ctx, "view change queue is full; the frame is dropped",
			"view_id", ev.ViewID, "kind", string(ev.Kind), "depth", viewOutboxDepth)
		return
	}
	if s.outbox.claim() {
		go s.drainViewEvents()
	}
}

// drainViewEvents publishes the queued changes in commit order.
func (s *Service) drainViewEvents() {
	for {
		if job, ok := s.outbox.pop(); ok {
			s.deliverView(job.sink, job.ev)
			continue
		}
		if s.outbox.retire() {
			return
		}
	}
}

// deliverView publishes one committed change off the request thread and records
// its age.
func (s *Service) deliverView(sink EventSink, ev ViewEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), viewPublishTimeout)
	defer cancel()
	if err := sink.PublishViewEvent(ctx, ev); err != nil {
		s.log.WarnContext(ctx, "failed to publish view change",
			"view_id", ev.ViewID, "kind", string(ev.Kind), "error", err)
	}
	lag := time.Since(ev.At)
	s.outbox.record(lag)
	if lag > viewPublishLagAlert {
		s.log.WarnContext(ctx, "view change delivery lag exceeds the threshold",
			"view_id", ev.ViewID, "kind", string(ev.Kind), "lag", lag.String(),
			"threshold", viewPublishLagAlert.String())
	}
}

// viewEvent renders one committed view as the published change.
func (s *Service) viewEvent(kind ViewEventKind, located viewContext, actor string) ViewEvent {
	return ViewEvent{
		Kind: kind, ViewID: located.view.ID, TableID: located.table.ID,
		Version: located.view.Version, Config: located.view.Config,
		ActorID: actor, At: s.now(), Audience: audienceOf(located),
	}
}

// audienceOf captures the visibility of one located view. The whitelist is
// split into users and groups so the consumer needs no subject-type switch.
func audienceOf(located viewContext) Audience {
	audience := Audience{Visibility: located.view.Visibility}
	if located.view.CreatedBy != nil {
		audience.CreatedBy = *located.view.CreatedBy
	}
	for _, subject := range located.subjects {
		switch subject.Type {
		case SubjectUser:
			audience.Users = append(audience.Users, subject.ID)
		case SubjectGroup:
			audience.Groups = append(audience.Groups, subject.ID)
		}
	}
	return audience
}

// visibleToAudience reports whether one caller sees a view with the supplied
// audience. A personal view is visible to its creator only, a restricted view to
// the creator and the whitelisted users and groups, and every other view to
// every caller that may read views of the table (D2.5).
func visibleToAudience(audience Audience, sub policy.Subject) bool {
	switch audience.Visibility {
	case VisibilityPersonal:
		return audience.CreatedBy != "" && audience.CreatedBy == sub.UserID
	case VisibilityRestricted:
		if audience.CreatedBy != "" && audience.CreatedBy == sub.UserID {
			return true
		}
		for _, userID := range audience.Users {
			if userID == sub.UserID {
				return true
			}
		}
		for _, groupID := range audience.Groups {
			for _, member := range sub.GroupIDs {
				if member == groupID {
					return true
				}
			}
		}
		return false
	default:
		return true
	}
}

// CanReceiveView answers whether one collaboration subscriber may receive the
// frames of one view: the view:read action on the view resource plus the
// commit-time audience of the view (D2.9). The identity of the subscriber is
// supplied explicitly because the frames are published from the request of an
// edit, not read from the request of the subscriber.
//
// The audience is an argument instead of a row lookup, so the answer also holds
// for a view that has just been deleted. Any failure is answered with false: a
// broken authorization query never delivers a frame.
func (s *Service) CanReceiveView(ctx context.Context, tenantID, userID, tableID, viewID string, audience Audience) bool {
	if tenantID == "" || userID == "" || tableID == "" || viewID == "" {
		return false
	}
	ctx = reqctx.WithTenantID(ctx, tenantID)
	ctx = reqctx.WithUserID(ctx, userID)
	sub, err := s.subject(ctx)
	if err != nil {
		return false
	}
	table, err := s.tableOf(ctx, tenantID, tableID)
	if err != nil {
		return false
	}
	if err := s.decide(ctx, sub, policy.Resource{
		Type: policy.ResourceView, ID: viewID, TenantID: table.TenantID,
		AppID: table.AppID, TableID: table.ID, ViewID: viewID,
	}, policy.PermViewRead); err != nil {
		return false
	}
	return visibleToAudience(audience, sub)
}
