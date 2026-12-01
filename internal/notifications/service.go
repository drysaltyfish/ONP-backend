package notifications

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// defaultBatchSize is the ceiling a composition without a configuration service
// applies. It mirrors the registered default of limit.batch_size, which is the
// value the production graph reads.
const defaultBatchSize = 1_000

// Deps is the composition input of the notification service.
type Deps struct {
	Pool *pgxpool.Pool
	// Log, Clock and IDs are injectable for deterministic replay.
	Log   *slog.Logger
	Clock clock.Clock
	IDs   idgen.Generator
	// Audit receives the read events inside the business transaction.
	Audit ports.AuditSink
	// Config resolves the batch ceiling of one read request (limit.batch_size).
	// A composition without it keeps the registered default, so a single-slice
	// build still bounds the ids one call may name.
	Config *configsvc.Service
}

// Service is the notification inbox.
type Service struct {
	pool    *pgxpool.Pool
	log     *slog.Logger
	clock   clock.Clock
	ids     idgen.Generator
	auditor ports.Auditor
	// config is the tenant configuration the read batch ceiling is read from.
	config *configsvc.Service
}

// New builds the service with production defaults for anything omitted.
func New(d Deps) *Service {
	clk := clock.Or(d.Clock)
	ids := idgen.Or(d.IDs)
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	auditor := ports.NewAuditor(ports.AuditOr(d.Audit, log), clk, log)
	return &Service{pool: d.Pool, log: log, clock: clk, ids: ids, auditor: auditor, config: d.Config}
}

// List reads one page of the caller's inbox, newest first. unreadOnly keeps
// only the rows the caller has not read yet, which is also how the client
// derives the unread count: the total of that filtered page.
func (s *Service) List(ctx context.Context, unreadOnly bool, form pagination.Form) (pagination.Page[Notification], error) {
	tenantID, userID, err := s.subject(ctx)
	if err != nil {
		return pagination.Page[Notification]{}, err
	}
	listed, listErr := listForUser(ctx, s.pool, tenantID, userID, unreadOnly, form.Limit, form.OffsetValue())
	items, err := db.One("notification", listed, listErr)
	if err != nil {
		return pagination.Page[Notification]{}, err
	}
	counted, countErr := countForUser(ctx, s.pool, tenantID, userID, unreadOnly)
	total, err := db.One("notification", counted, countErr)
	if err != nil {
		return pagination.Page[Notification]{}, err
	}
	return pagination.NewOffsetPage(items, int(total)), nil
}

// MarkRead flips the named notifications of the caller to read. The call is
// idempotent: an already read row keeps its first read_at and writes no second
// audit entry, so a retried request is harmless. An id the caller does not own
// — another user, another tenant, a missing one — is the same 404.
//
// One request may name at most limit.batch_size ids: the ceiling is the same
// registered key every other bulk endpoint uses, so the inbox does not invent a
// second one. An oversized request is a 422 and flips nothing, because the check
// runs before the transaction opens.
func (s *Service) MarkRead(ctx context.Context, ids []string) error {
	tenantID, userID, err := s.subject(ctx)
	if err != nil {
		return err
	}
	unique, err := normalizeIDs(ids)
	if err != nil {
		return err
	}
	if batchLimit := s.batchLimit(tenantID); int64(len(unique)) > batchLimit {
		return errBatchTooLarge(int64(len(unique)), batchLimit)
	}
	now := s.now()
	return db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		owned, ownedErr := countOwned(ctx, tx, tenantID, userID, unique)
		count, err := db.One("notification", owned, ownedErr)
		if err != nil {
			return err
		}
		if count != int64(len(unique)) {
			return errNotificationNotFound()
		}
		read, readErr := markReadRows(ctx, tx, tenantID, userID, unique, now)
		marks, err := db.One("notification", read, readErr)
		if err != nil {
			return err
		}
		if len(marks) == 0 {
			// Nothing was unread: a repeated call is a no-op with no audit entry.
			return nil
		}
		// One row for the batch, not one per notification: the audited fact is
		// "this caller read this batch of the inbox", and a row per notification
		// would make the highest-frequency low-value write of the system its
		// largest audit producer (ticket 19).
		return s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: tenantID, Action: "notification.read", ResourceType: "notification",
			After: map[string]any{"count": len(marks)},
		})
	})
}

// Deliver writes one notification per resolved mention, inside the caller's
// transaction. The comment slice owns the decision of who may be notified; this
// method only records it, so the two rows commit or roll back together.
func (s *Service) Deliver(ctx context.Context, tx pgx.Tx, mentions []Mention) error {
	now := s.now()
	for _, mention := range mentions {
		if mention.UserID == "" || mention.CommentID == "" {
			continue
		}
		if err := insertNotification(ctx, tx, Notification{
			ID: s.ids.New(), TenantID: mention.TenantID, UserID: mention.UserID,
			Kind: KindMention, ActorID: mention.ActorID,
			ResourceType: ResourceComment, ResourceID: mention.CommentID,
			Payload: map[string]any{
				"comment_id": mention.CommentID, "record_id": mention.RecordID,
				"table_id": mention.TableID, "app_id": mention.AppID,
			},
			CreatedAt: now,
		}); err != nil {
			return err
		}
	}
	return nil
}

// --- helpers ---

// subject resolves the caller of an inbox request. An inbox belongs to one
// user of one tenant; a platform administrator has neither, so the answer is
// the same 401 a missing credential produces.
func (s *Service) subject(ctx context.Context) (string, string, error) {
	tenantID, userID := reqctx.TenantID(ctx), reqctx.UserID(ctx)
	if tenantID == "" || userID == "" {
		return "", "", errs.Unauthorized("auth.token_missing", "missing bearer token")
	}
	return tenantID, userID, nil
}

// normalizeIDs trims, drops blanks and dedupes the requested ids. An empty set
// is a validation failure rather than a silent no-op.
func normalizeIDs(ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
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
	if len(out) == 0 {
		return nil, errIDsRequired()
	}
	return out, nil
}

// batchLimit is the effective limit.batch_size of the tenant: the largest set of
// ids one read request may name. The key is shared with the record batch
// endpoints instead of introducing a second inbox-only ceiling.
func (s *Service) batchLimit(tenantID string) int64 {
	if s.config == nil {
		return defaultBatchSize
	}
	value := s.config.Limits().Limit(tenantID, configsvc.KeyBatchSize)
	if value <= 0 {
		return defaultBatchSize
	}
	return value
}

// errBatchTooLarge reports a read request that names more ids than
// limit.batch_size. The ceiling is a request shape, so it is the same 422 the
// record batch endpoints raise for the same key.
func errBatchTooLarge(current, limit int64) *errs.Error {
	e := errs.New("limit.batch_size_exceeded", http.StatusUnprocessableEntity, "batch size limit exceeded")
	e.Details = map[string]any{"resource": configsvc.KeyBatchSize, "current": current, "limit": limit}
	return e
}

func (s *Service) now() time.Time { return s.clock.Now().UTC() }
