package views

import (
	"context"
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

// publishView hands one committed change to the channel. A failure is logged
// and swallowed: the write is committed, and the catch-up semantics of the view
// channel is snapshot consistency, so the frame is only a hint that the client
// may also obtain by pulling GET /v1/views/{id}.
func (s *Service) publishView(ctx context.Context, ev ViewEvent) {
	if s.sink == nil {
		return
	}
	if err := s.sink.PublishViewEvent(context.WithoutCancel(ctx), ev); err != nil {
		s.log.WarnContext(ctx, "failed to publish view change",
			"view_id", ev.ViewID, "kind", string(ev.Kind), "error", err)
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
