package notifications

import (
	"context"
	"encoding/json"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

// rowScanner is satisfied by pgx.Row and pgx.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

// notificationColumns is the read projection of one notification row.
const notificationColumns = "n.id, n.tenant_id, n.user_id, n.kind, n.actor_id, " +
	"n.resource_type, n.resource_id, n.payload::text, n.read_at, n.created_at"

// resourceDeletedExpr derives the "target is gone" flag at read time: a
// notification outlives its comment (history stays queryable), but a client
// must not offer to open a comment that no longer exists. A resource type with
// no delete marker is never reported deleted.
const resourceDeletedExpr = "CASE WHEN n.resource_type = 'comment' THEN NOT EXISTS (" +
	"SELECT 1 FROM comments c WHERE c.id = n.resource_id AND c.deleted_at IS NULL) ELSE false END"

const notificationSelect = "SELECT " + notificationColumns + ", " + resourceDeletedExpr +
	" FROM notifications n"

func scanNotification(row rowScanner) (Notification, error) {
	var (
		notification Notification
		payload      string
	)
	if err := row.Scan(&notification.ID, &notification.TenantID, &notification.UserID,
		&notification.Kind, &notification.ActorID, &notification.ResourceType,
		&notification.ResourceID, &payload, &notification.ReadAt, &notification.CreatedAt,
		&notification.ResourceDeleted); err != nil {
		return Notification{}, err
	}
	if err := json.Unmarshal([]byte(payload), &notification.Payload); err != nil {
		return Notification{}, err
	}
	if notification.Payload == nil {
		notification.Payload = map[string]any{}
	}
	return notification, nil
}

// listForUser reads one page of the inbox, newest first. The tenant is part of
// the key, so a forged user id never crosses the tenant boundary.
func listForUser(ctx context.Context, q db.Querier, tenantID, userID string, unreadOnly bool, limit, offset int) ([]Notification, error) {
	rows, err := q.Query(ctx, notificationSelect+
		" WHERE n.tenant_id=$1 AND n.user_id=$2 AND ($3::boolean = false OR n.read_at IS NULL)"+
		" ORDER BY n.created_at DESC, n.id DESC LIMIT $4 OFFSET $5",
		tenantID, userID, unreadOnly, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, func(row pgx.Rows) (Notification, error) { return scanNotification(row) })
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = make([]Notification, 0)
	}
	return out, nil
}

// countForUser counts the rows the same filter matches, the total of the page.
func countForUser(ctx context.Context, q db.Querier, tenantID, userID string, unreadOnly bool) (int64, error) {
	var total int64
	err := q.QueryRow(ctx, "SELECT count(*) FROM notifications "+
		"WHERE tenant_id=$1 AND user_id=$2 AND ($3::boolean = false OR read_at IS NULL)",
		tenantID, userID, unreadOnly).Scan(&total)
	return total, err
}

// countOwned counts how many of the requested ids the caller actually owns.
func countOwned(ctx context.Context, q db.Querier, tenantID, userID string, ids []string) (int64, error) {
	var total int64
	err := q.QueryRow(ctx, "SELECT count(*) FROM notifications "+
		"WHERE tenant_id=$1 AND user_id=$2 AND id = ANY($3::text[])",
		tenantID, userID, ids).Scan(&total)
	return total, err
}

// readMark is one notification the update turned unread → read; the audit
// entry needs its kind.
type readMark struct {
	ID   string
	Kind string
}

// markReadRows flips the unread rows of the caller and returns exactly the
// rows it changed: a second call with the same ids returns nothing, which is
// what keeps the audit trail free of duplicate read events.
func markReadRows(ctx context.Context, q db.Querier, tenantID, userID string, ids []string, at time.Time) ([]readMark, error) {
	rows, err := q.Query(ctx, "UPDATE notifications SET read_at=$4 "+
		"WHERE tenant_id=$1 AND user_id=$2 AND id = ANY($3::text[]) AND read_at IS NULL "+
		"RETURNING id, kind", tenantID, userID, ids, at)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return db.Collect(rows, func(row pgx.Rows) (readMark, error) {
		var mark readMark
		err := row.Scan(&mark.ID, &mark.Kind)
		return mark, err
	})
}

// insertNotification appends one inbox row. ON CONFLICT DO NOTHING makes a
// duplicated delivery harmless: the mention notification of one recipient and
// one comment exists once.
func insertNotification(ctx context.Context, q db.Querier, n Notification) error {
	payload, err := json.Marshal(n.Payload)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, "INSERT INTO notifications (id, tenant_id, user_id, kind, actor_id, "+
		"resource_type, resource_id, payload, read_at, created_at) "+
		"VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9,$10) ON CONFLICT DO NOTHING",
		n.ID, n.TenantID, n.UserID, n.Kind, n.ActorID, n.ResourceType, n.ResourceID,
		string(payload), n.ReadAt, n.CreatedAt)
	return err
}
