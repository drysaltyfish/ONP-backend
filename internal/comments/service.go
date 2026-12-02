package comments

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RecordReader is the record read seam of the comment surface. The records
// slice owns the read authorization, the row predicate and the field trimming,
// so a comment endpoint answers 403/404 exactly like the record read does and
// never leaks the existence of a row the caller may not see.
type RecordReader interface {
	GetRecord(ctx context.Context, tableID, recordID string) (records.Record, error)
}

// Deps is the composition input of the comment service.
type Deps struct {
	Pool *pgxpool.Pool
	// Log, Clock and IDs are injectable for deterministic replay.
	Log   *slog.Logger
	Clock clock.Clock
	IDs   idgen.Generator
	// Audit receives the comment events inside the business transaction.
	Audit ports.AuditSink
	// Policy is the single authorization layer; the comment actions live on
	// the table resource, so the table bindings apply.
	Policy *policy.Service
	// Records is the read seam of the record slice.
	Records RecordReader
	// Config resolves the mention cap of the tenant (limit.mentions_per_comment).
	// A composition without it keeps the registered default, so a single-slice
	// build still refuses an oversized mention list.
	Config *configsvc.Service
	// Notifications delivers the mention notifications inside the comment
	// transaction. A comment that names someone must not store a mention whose
	// notification was never delivered, so a missing sink is an internal error
	// rather than a silent skip.
	Notifications MentionNotifier
}

// Service is the comment service.
type Service struct {
	pool    *pgxpool.Pool
	log     *slog.Logger
	clock   clock.Clock
	ids     idgen.Generator
	auditor ports.Auditor
	policy  *policy.Service
	records RecordReader
	// notifications is the delivery seam of the mention notifications.
	notifications MentionNotifier
	// config is the tenant configuration the mention cap is read from.
	config *configsvc.Service
	// directory resolves the mention principals: existence, tenant and status
	// of users and groups come from the identity slice, never from a copy.
	directory *identity.Store
}

// New builds the service with production defaults for anything omitted.
//
// The policy service, the record read pipeline and the notification sink are
// required. All three are constructor input and none closes a dependency cycle,
// so a missing one fails here, while the graph is assembled, instead of
// becoming a request-time 500 (ticket 39). Config keeps its documented default
// (the registered mention cap) because it is the one seam with a correct
// fallback.
func New(d Deps) (*Service, error) {
	if d.Policy == nil {
		return nil, errors.New("comments: the policy service is required")
	}
	if d.Records == nil {
		return nil, errors.New("comments: the record read pipeline is required")
	}
	if d.Notifications == nil {
		return nil, errors.New("comments: the notification sink is required")
	}
	clk := clock.Or(d.Clock)
	ids := idgen.Or(d.IDs)
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	auditor := ports.NewAuditor(ports.AuditOr(d.Audit, log), clk, log)
	return &Service{
		pool: d.Pool, log: log, clock: clk, ids: ids, auditor: auditor,
		policy: d.Policy, records: d.Records, config: d.Config,
		notifications: d.Notifications, directory: identity.NewStore(d.Pool),
	}, nil
}

// Create publishes one comment on a record. The caller must read the record,
// must fall inside its row predicate and must hold table comment:create.
func (s *Service) Create(ctx context.Context, recordID string, in CreateInput) (Comment, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return Comment{}, err
	}
	target, err := s.target(ctx, s.pool, sub.TenantID, recordID)
	if err != nil {
		return Comment{}, err
	}
	if err := s.check(ctx, sub, target, policy.PermTableCommentCreate); err != nil {
		return Comment{}, err
	}
	if err := s.readable(ctx, target, recordID); err != nil {
		return Comment{}, err
	}
	body, err := normalizeBody(in.Body)
	if err != nil {
		return Comment{}, err
	}
	mentions := normalizeMentions(in.Mentions)
	// The cap is decided against the named list before any principal is resolved:
	// an oversized @ list is a 422 of the request, never a fan-out of identity and
	// record reads. The remaining budget is handed to the resolver, which charges
	// every group member it expands.
	mentionLimit := s.mentionLimit(sub.TenantID)
	if int64(len(mentions)) > mentionLimit {
		return Comment{}, errMentionLimit(int64(len(mentions)), mentionLimit)
	}
	// The mention decision is taken before the write: the record read seam asks
	// the authorization layer for each mentioned user, and a failure there must
	// not leave a half-written discussion behind.
	targets, err := s.resolveMentions(ctx, sub.TenantID, target.TableID, recordID, sub.UserID, mentions, mentionLimit)
	if err != nil {
		return Comment{}, err
	}

	var created Comment
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		// The record lock is the serialization point of the per-record cap: the
		// count read below cannot be invalidated by a concurrent comment write.
		locked, lockErr := lockRecordTarget(ctx, tx, sub.TenantID, recordID)
		if _, err := db.One("record", locked, lockErr); err != nil {
			return err
		}
		counted, countErr := countActiveComments(ctx, tx, recordID)
		current, err := db.One("comment", counted, countErr)
		if err != nil {
			return err
		}
		if current >= MaxPerRecord {
			return errLimitExceeded(int(current) + 1)
		}
		fieldID, err := s.resolveField(ctx, tx, locked.TableID, in.FieldID)
		if err != nil {
			return err
		}
		parentID, rootID, err := s.resolveParent(ctx, tx, sub.TenantID, recordID, in.ParentID)
		if err != nil {
			return err
		}
		now := s.now()
		comment := Comment{
			ID: s.ids.New(), TenantID: sub.TenantID, AppID: locked.AppID, TableID: locked.TableID,
			RecordID: recordID, FieldID: fieldID, ParentID: parentID, RootID: rootID,
			AuthorID: sub.UserID, Body: body, Mentions: mentions, CreatedAt: now, UpdatedAt: now,
		}
		if err := insertComment(ctx, tx, comment); err != nil {
			return err
		}
		// The mentions, their notifications and the comment are one unit: the
		// notification rows commit with the discussion they belong to.
		if err := s.recordMentions(ctx, tx, comment, targets); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "comment.create", ResourceType: "comment", ResourceID: comment.ID,
			After: map[string]any{
				"table_id": locked.TableID, "record_id": recordID,
				"parent_id": parentID, "field_id": fieldID,
			},
		}); err != nil {
			return err
		}
		created = comment
		return nil
	})
	created, err = db.One("comment", created, txErr)
	if err != nil {
		return Comment{}, err
	}
	return created, nil
}

// List reads one page of the comments of a record the caller may read. It takes
// the resolved pagination form and returns the shared page envelope, so the
// slice owns neither the request shape nor the response wrapper. The total is
// the number of active comments of the record, so a client can page through the
// thread without a second count.
func (s *Service) List(ctx context.Context, recordID string, form pagination.Form) (pagination.Page[Comment], error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return pagination.Page[Comment]{}, err
	}
	target, err := s.target(ctx, s.pool, sub.TenantID, recordID)
	if err != nil {
		return pagination.Page[Comment]{}, err
	}
	if err := s.readable(ctx, target, recordID); err != nil {
		return pagination.Page[Comment]{}, err
	}
	listed, listErr := commentsByRecord(ctx, s.pool, sub.TenantID, recordID, form.Limit, form.OffsetValue())
	items, err := db.One("comment", listed, listErr)
	if err != nil {
		return pagination.Page[Comment]{}, err
	}
	counted, countErr := countActiveComments(ctx, s.pool, recordID)
	total, err := db.One("comment", counted, countErr)
	if err != nil {
		return pagination.Page[Comment]{}, err
	}
	return pagination.NewOffsetPage(items, int(total)), nil
}

// Update changes the body and/or the resolve flag of one comment. The author
// and a holder of comment:manage may edit; anyone else is refused with
// perm.denied.
func (s *Service) Update(ctx context.Context, commentID string, patch Patch) (Comment, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return Comment{}, err
	}
	row, rowErr := commentByID(ctx, s.pool, sub.TenantID, commentID)
	current, err := db.One("comment", row, rowErr)
	if err != nil {
		return Comment{}, hiddenComment(err)
	}
	target, err := s.target(ctx, s.pool, sub.TenantID, current.RecordID)
	if err != nil {
		return Comment{}, hiddenComment(err)
	}
	// A comment is only as visible as the record it belongs to: an invisible
	// record hides its comments behind the same 404, while every other failure
	// (an unauthenticated subject, a database fault) keeps its classification.
	if err := s.readable(ctx, target, current.RecordID); err != nil {
		return Comment{}, hiddenComment(err)
	}
	manage, err := s.canManage(ctx, sub, target)
	if err != nil {
		return Comment{}, err
	}
	if current.AuthorID != sub.UserID && !manage {
		return Comment{}, errNotAllowed()
	}
	body := current.Body
	if patch.Body != nil {
		if body, err = normalizeBody(*patch.Body); err != nil {
			return Comment{}, err
		}
	}

	var updated Comment
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		locked, lockErr := commentByIDForUpdate(ctx, tx, sub.TenantID, commentID)
		stored, err := db.One("comment", locked, lockErr)
		if err != nil {
			return hiddenComment(err)
		}
		bodyChanged := stored.Body != body
		stored.Body = body
		if patch.Resolved != nil {
			if *patch.Resolved && stored.ResolvedAt == nil {
				now := s.now()
				actor := sub.UserID
				stored.ResolvedAt = &now
				stored.ResolvedBy = &actor
			}
			if !*patch.Resolved {
				stored.ResolvedAt = nil
				stored.ResolvedBy = nil
			}
		}
		stored.UpdatedAt = s.now()
		if err := updateCommentRow(ctx, tx, stored); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "comment.update", ResourceType: "comment", ResourceID: stored.ID,
			After: map[string]any{
				"table_id": stored.TableID, "record_id": stored.RecordID,
				"resolved": stored.ResolvedAt != nil, "body_changed": bodyChanged,
			},
		}); err != nil {
			return err
		}
		updated = stored
		return nil
	})
	updated, err = db.One("comment", updated, txErr)
	if err != nil {
		return Comment{}, err
	}
	return updated, nil
}

// Delete soft deletes one comment. The author and a holder of comment:manage
// may delete; anyone else is refused with perm.denied.
func (s *Service) Delete(ctx context.Context, commentID string) error {
	sub, err := s.subject(ctx)
	if err != nil {
		return err
	}
	row, rowErr := commentByID(ctx, s.pool, sub.TenantID, commentID)
	current, err := db.One("comment", row, rowErr)
	if err != nil {
		return hiddenComment(err)
	}
	target, err := s.target(ctx, s.pool, sub.TenantID, current.RecordID)
	if err != nil {
		return hiddenComment(err)
	}
	if err := s.readable(ctx, target, current.RecordID); err != nil {
		return hiddenComment(err)
	}
	manage, err := s.canManage(ctx, sub, target)
	if err != nil {
		return err
	}
	if current.AuthorID != sub.UserID && !manage {
		return errNotAllowed()
	}
	return db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		locked, lockErr := commentByIDForUpdate(ctx, tx, sub.TenantID, commentID)
		stored, err := db.One("comment", locked, lockErr)
		if err != nil {
			return hiddenComment(err)
		}
		now := s.now()
		if err := softDeleteComment(ctx, tx, sub.TenantID, stored.ID, now); err != nil {
			return err
		}
		return s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "comment.delete", ResourceType: "comment", ResourceID: stored.ID,
			Before: map[string]any{"table_id": stored.TableID, "record_id": stored.RecordID},
			After:  map[string]any{"table_id": stored.TableID, "record_id": stored.RecordID},
		})
	})
}

// hiddenComment folds the answers that mean "you cannot see this comment" onto
// the surface's single 404: the record is outside the caller's read scope or
// row predicate, the comment belongs to another tenant or is soft deleted.
// Everything else - a missing policy or record dependency, an unauthenticated
// subject, a database fault - keeps its own classification and is re-raised, so
// the slice never reports a broken database as a missing comment
// (docs/agents/persistence.md §2: the db layer classifies, the slice re-raises).
func hiddenComment(err error) error {
	typed, ok := errs.As(err)
	if !ok {
		return err
	}
	switch typed.Code {
	case "comment.not_found", "resource.not_found", policy.CodePermDenied, policy.CodeRowForbidden:
		return errCommentNotFound()
	}
	return err
}

// --- helpers ---

func (s *Service) subject(ctx context.Context) (policy.Subject, error) {
	return s.policy.SubjectFrom(ctx)
}

// target locates the table and application of one record. A record of another
// tenant, a soft-deleted record and a record whose table is gone are all the
// canonical 404.
func (s *Service) target(ctx context.Context, q db.Querier, tenantID, recordID string) (recordTarget, error) {
	row, rowErr := recordTargetOf(ctx, q, tenantID, recordID)
	return db.One("record", row, rowErr)
}

// check answers one authorization question for a table action.
func (s *Service) check(ctx context.Context, sub policy.Subject, target recordTarget, perm policy.Permission) error {
	decision, err := s.decide(ctx, sub, target, perm)
	if err != nil {
		return err
	}
	if !decision.Allowed {
		return policy.ErrorFor(decision)
	}
	return nil
}

// canManage reports whether the subject holds comment:manage on the table.
func (s *Service) canManage(ctx context.Context, sub policy.Subject, target recordTarget) (bool, error) {
	decision, err := s.decide(ctx, sub, target, policy.PermTableCommentManage)
	if err != nil {
		return false, err
	}
	return decision.Allowed, nil
}

func (s *Service) decide(ctx context.Context, sub policy.Subject, target recordTarget, perm policy.Permission) (policy.Decision, error) {
	res := policy.Resource{
		Type: policy.ResourceTable, ID: target.TableID, TenantID: sub.TenantID,
		AppID: target.AppID, TableID: target.TableID,
	}
	return s.policy.Decide(ctx, sub, res, perm)
}

// readable applies the record read seam: the record must exist inside the
// caller's read scope and row predicate, otherwise the answer is the 403/404
// the record read already produces.
func (s *Service) readable(ctx context.Context, target recordTarget, recordID string) error {
	_, err := s.records.GetRecord(ctx, target.TableID, recordID)
	return err
}

// resolveField normalizes the optional cell target: an empty member is no
// target at all, and a non-empty one must name an active field of the table.
func (s *Service) resolveField(ctx context.Context, q db.Querier, tableID string, raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	fieldID := strings.TrimSpace(*raw)
	if fieldID == "" {
		return nil, nil
	}
	exists, err := fieldExistsInTable(ctx, q, tableID, fieldID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, errFieldUnknown(fieldID)
	}
	return &fieldID, nil
}

// resolveParent normalizes the optional reply target. A thread is one level
// deep: the reply keeps the comment it answered in parent_id and the thread
// root in root_id, so a reply to a reply stays in the same thread instead of
// opening a second level. The parent must be an active comment of the same
// record.
func (s *Service) resolveParent(ctx context.Context, q db.Querier, tenantID, recordID string, raw *string) (*string, *string, error) {
	if raw == nil {
		return nil, nil, nil
	}
	parentID := strings.TrimSpace(*raw)
	if parentID == "" {
		return nil, nil, nil
	}
	row, rowErr := commentByID(ctx, q, tenantID, parentID)
	parent, err := db.One("comment", row, rowErr)
	if err != nil {
		if typed, ok := errs.As(err); ok && typed.Code == "resource.not_found" {
			return nil, nil, errParentUnknown()
		}
		return nil, nil, err
	}
	if parent.RecordID != recordID {
		return nil, nil, errParentRecord()
	}
	rootID := parent.ID
	if parent.RootID != nil {
		rootID = *parent.RootID
	}
	return &parentID, &rootID, nil
}

// normalizeBody validates one comment body: it must carry text and stay within
// the 10,000 character bound.
func normalizeBody(body string) (string, error) {
	if strings.TrimSpace(body) == "" {
		reason := "body is required"
		return "", errValidation(reason, []map[string]any{errFieldDiagnostic("body", reason)})
	}
	if utf8.RuneCountInString(body) > MaxBodyLength {
		reason := "body is longer than 10000 characters"
		return "", errValidation(reason, []map[string]any{errFieldDiagnostic("body", reason)})
	}
	return body, nil
}

// normalizeMentions drops blanks and duplicates and never returns nil, so the
// stored document and the JSON response always carry an array.
func normalizeMentions(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, id := range in {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// mentionLimit is the effective limit.mentions_per_comment of the tenant: how
// many principals one comment may name, counting each group member an @ expands
// to. It bounds the identity and record reads of the mention path, not just the
// size of the submitted array (a group mention amplifies by its members). A
// composition without a configuration service keeps the registered default.
func (s *Service) mentionLimit(tenantID string) int64 {
	fallback := int64(DefaultMentionsPerComment)
	if s.config == nil {
		return fallback
	}
	value := s.config.Limits().Limit(tenantID, configsvc.KeyMentionsPerComment)
	if value <= 0 {
		return fallback
	}
	return value
}

func (s *Service) now() time.Time { return s.clock.Now().UTC() }
