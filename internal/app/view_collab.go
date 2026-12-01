package app

import (
	"context"

	"github.com/bitnp/onp-backend/internal/collab"
	"github.com/bitnp/onp-backend/internal/views"
)

// The composition seam of the view configuration channel (ticket 12, spec
// D2.9/D5.6). Two slices meet here and nowhere else:
//
//   - the view slice publishes a committed change through its EventSink, and
//     never imports the channel;
//   - the collaboration channel owns the frame and the delivery, and takes the
//     view:read decision as a function, so it never imports the view slice.
//
// The adapter below is the only place that knows both, which keeps the
// dependency direction of D1.2 intact.

// viewEventSink publishes the committed view changes of the view slice to the
// collaboration channel.
type viewEventSink struct{ collab *collab.Service }

// PublishViewEvent implements views.EventSink.
func (s viewEventSink) PublishViewEvent(ctx context.Context, ev views.ViewEvent) error {
	return s.collab.PublishViewEvent(ctx, collab.ViewEvent{
		Kind: string(ev.Kind), ViewID: ev.ViewID, TableID: ev.TableID,
		Version: ev.Version, Config: ev.Config, ActorID: ev.ActorID, At: ev.At,
		Audience: collab.ViewAudience{
			Visibility: string(ev.Audience.Visibility), CreatedBy: ev.Audience.CreatedBy,
			Users: ev.Audience.Users, Groups: ev.Audience.Groups,
		},
	})
}

// wireViewCollab connects the two sides. The view slice already exists when the
// channel is built, so the visibility filter is wired directly and the publish
// hook is installed afterwards (the channel is the later of the two).
func wireViewCollab(viewSvc *views.Service, channel *collab.Service) {
	channel.SetViewAccess(func(ctx context.Context, tenantID, userID string, ev collab.ViewEvent) bool {
		return viewSvc.CanReceiveView(ctx, tenantID, userID, ev.TableID, ev.ViewID, views.Audience{
			Visibility: views.Visibility(ev.Audience.Visibility), CreatedBy: ev.Audience.CreatedBy,
			Users: ev.Audience.Users, Groups: ev.Audience.Groups,
		},
		)
	})
	viewSvc.SetEventSink(viewEventSink{collab: channel})
}
