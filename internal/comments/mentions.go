package comments

import (
	"context"
	"errors"
	"net/http"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/notifications"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
)

// MentionNotifier is the delivery seam of the mention notifications: the
// notification slice owns the rows, the comment slice owns the decision of who
// may be notified.
type MentionNotifier interface {
	Deliver(ctx context.Context, tx pgx.Tx, mentions []notifications.Mention) error
}

// DefaultMentionsPerComment is the cap a composition without a configuration
// service applies. It mirrors the registered default of
// limit.mentions_per_comment, which is the value the production graph reads.
const DefaultMentionsPerComment = 50

// The principal types of one mention row.
const (
	mentionUser  = "user"
	mentionGroup = "group"
)

// mentionTarget is one resolved mention: the principal exactly as the author
// wrote it, and the active users of this tenant it expands to. A user principal
// expands to itself; a group expands to its members.
type mentionTarget struct {
	principalType string
	principalID   string
	recipients    []string
}

// resolveMentions turns the stored mentions[] into resolved principals.
//
// A mention names a principal, never a display string: the author supplies
// ids, and an id that is not an active user or group of this tenant is dropped
// without a row and without a message. The body keeps the plain text either
// way, so an unknown @ reads as ordinary text instead of becoming an oracle for
// account existence.
//
// The recipient set of a target is the subset that may read the record, judged
// through the record read seam (which carries the row predicate). The author is
// never a recipient of their own comment.
//
// limit is the mention budget of one comment: every named id occupies one slot
// and every group member a group expands to occupies another, so the budget
// bounds the identity and record reads the @ costs without a second rule for
// groups. The budget is charged before the expensive read of each principal, so
// a group that would blow it is refused at the crossing member.
func (s *Service) resolveMentions(ctx context.Context, tenantID, tableID, recordID, authorID string, ids []string, limit int64) ([]mentionTarget, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// The named principals are already counted by the caller, which refused the
	// list before reaching here; slots starts at that floor.
	slots := int64(len(ids))
	if slots > limit {
		return nil, errMentionLimit(slots, limit)
	}
	targets := make([]mentionTarget, 0, len(ids))
	for _, id := range ids {
		user, err := s.directory.User(ctx, s.pool, id)
		switch {
		case err == nil:
			if !mentionableUser(user, tenantID) {
				continue
			}
			allowed, err := s.canReadRecordAs(ctx, tenantID, user.ID, tableID, recordID)
			if err != nil {
				return nil, err
			}
			target := mentionTarget{principalType: mentionUser, principalID: user.ID}
			if allowed && user.ID != authorID {
				target.recipients = []string{user.ID}
			}
			targets = append(targets, target)
			continue
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, err
		}
		group, err := s.directory.Group(ctx, s.pool, id)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			return nil, err
		}
		if group.TenantID != tenantID {
			continue
		}
		members, err := s.directory.GroupMembers(ctx, s.pool, group.ID)
		if err != nil {
			return nil, err
		}
		target := mentionTarget{principalType: mentionGroup, principalID: group.ID}
		seen := make(map[string]struct{}, len(members))
		for _, member := range members {
			// One slot per expanded member, charged before the record read: whether
			// the member can read the record or not, the expansion is what a client
			// can amplify through a single group id.
			slots++
			if slots > limit {
				return nil, errMentionLimit(slots, limit)
			}
			if !mentionableUser(member, tenantID) || member.ID == authorID {
				continue
			}
			if _, duplicate := seen[member.ID]; duplicate {
				continue
			}
			allowed, err := s.canReadRecordAs(ctx, tenantID, member.ID, tableID, recordID)
			if err != nil {
				return nil, err
			}
			if !allowed {
				continue
			}
			seen[member.ID] = struct{}{}
			target.recipients = append(target.recipients, member.ID)
		}
		targets = append(targets, target)
	}
	return targets, nil
}

// recordMentions stores the resolved mentions of one comment and delivers their
// notifications, inside the comment transaction: the mention rows, the
// notification rows and the comment commit or roll back together. notified
// records whether the mention produced a notification, which is the fact the
// audit entry reports for a mentioned principal without read permission.
func (s *Service) recordMentions(ctx context.Context, tx pgx.Tx, comment Comment, targets []mentionTarget) error {
	if len(targets) == 0 {
		return nil
	}
	now := s.now()
	deliver := make([]notifications.Mention, 0, len(targets))
	delivered := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		notified := len(target.recipients) > 0
		if err := insertMention(ctx, tx, mentionRow{
			ID: s.ids.New(), CommentID: comment.ID, PrincipalType: target.principalType,
			PrincipalID: target.principalID, Notified: notified, CreatedAt: now,
		}); err != nil {
			return err
		}
		for _, userID := range target.recipients {
			if _, duplicate := delivered[userID]; duplicate {
				continue
			}
			delivered[userID] = struct{}{}
			deliver = append(deliver, notifications.Mention{
				TenantID: comment.TenantID, UserID: userID, ActorID: comment.AuthorID,
				CommentID: comment.ID, RecordID: comment.RecordID,
				TableID: comment.TableID, AppID: comment.AppID,
			})
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: comment.TenantID, Action: "comment.mention", ResourceType: "comment",
			ResourceID: comment.ID,
			After: map[string]any{
				"table_id": comment.TableID, "record_id": comment.RecordID,
				"principal_type": target.principalType, "principal_id": target.principalID,
				"notified": notified,
			},
		}); err != nil {
			return err
		}
	}
	if len(deliver) == 0 {
		return nil
	}
	if s.notifications == nil {
		return errNotConfigured("notification sink")
	}
	return s.notifications.Deliver(ctx, tx, deliver)
}

// canReadRecordAs asks the record read seam whether userID may read the record,
// on behalf of the mentioned user rather than the caller. A permission denial,
// a row-predicate miss and an invisible record are all "no" (the answer is
// never surfaced to the author); any other failure aborts the comment instead of
// silently dropping a notification.
func (s *Service) canReadRecordAs(ctx context.Context, tenantID, userID, tableID, recordID string) (bool, error) {
	if s.records == nil {
		return false, errNotConfigured("record read pipeline")
	}
	as := reqctx.WithTenantID(ctx, tenantID)
	as = reqctx.WithUserID(as, userID)
	_, err := s.records.GetRecord(as, tableID, recordID)
	if err == nil {
		return true, nil
	}
	typed, ok := errs.As(err)
	if !ok {
		return false, err
	}
	switch typed.Code {
	case policy.CodePermDenied, policy.CodeRowForbidden, "resource.not_found":
		return false, nil
	}
	return false, err
}

// errMentionLimit refuses a comment that names more principals than
// limit.mentions_per_comment allows. current is the number of slots counted when
// the request crossed the cap - the named list, or the named list plus the group
// members expanded so far - so a client sees how far over it is without the
// server resolving the rest. Exceeding a request-shaped limit is a 422, and the
// request leaves no comment, mention, notification or audit row behind: the cap
// is decided before the write transaction opens.
func errMentionLimit(current, limit int64) *errs.Error {
	e := errs.New("limit.mention_count_exceeded", http.StatusUnprocessableEntity, "mention count limit exceeded")
	e.Details = map[string]any{"resource": configsvc.KeyMentionsPerComment, "current": current, "limit": limit}
	return e
}

// errNotConfigured is the single internal error of the slice: a missing service
// dependency is a programming error, not a request failure.
func errNotConfigured(what string) *errs.Error {
	return errs.Internal(errors.New("comments: " + what + " is not configured"))
}

// mentionableUser reports whether one identity user is a mentionable principal:
// a same-tenant, active account. A platform administrator has no tenant and a
// disabled account cannot be notified, so neither is mentionable.
func mentionableUser(user identity.User, tenantID string) bool {
	return user.TenantID != nil && *user.TenantID == tenantID && user.Status == "active"
}
