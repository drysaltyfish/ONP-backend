package comments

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

const commentColumns = "id, tenant_id, app_id, table_id, record_id, field_id, parent_id, root_id, " +
	"author_id, body, mentions::text, resolved_at, resolved_by, deleted_at, created_at, updated_at"

// commentInsertColumns is the writable column list: the read list projects the
// mentions as text, an insert passes them as a jsonb parameter.
const commentInsertColumns = "id, tenant_id, app_id, table_id, record_id, field_id, parent_id, root_id, " +
	"author_id, body, mentions, resolved_at, resolved_by, deleted_at, created_at, updated_at"

func scanComment(row rowScanner) (Comment, error) {
	var (
		comment  Comment
		mentions string
	)
	if err := row.Scan(&comment.ID, &comment.TenantID, &comment.AppID, &comment.TableID,
		&comment.RecordID, &comment.FieldID, &comment.ParentID, &comment.RootID,
		&comment.AuthorID, &comment.Body, &mentions, &comment.ResolvedAt, &comment.ResolvedBy,
		&comment.DeletedAt, &comment.CreatedAt, &comment.UpdatedAt); err != nil {
		return Comment{}, err
	}
	if err := json.Unmarshal([]byte(mentions), &comment.Mentions); err != nil {
		return Comment{}, err
	}
	comment.Mentions = normalizeMentions(comment.Mentions)
	return comment, nil
}

func insertComment(ctx context.Context, q db.Querier, comment Comment) error {
	mentions, err := json.Marshal(comment.Mentions)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, "INSERT INTO comments ("+commentInsertColumns+") VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::jsonb,$12,$13,$14,$15,$16)",
		comment.ID, comment.TenantID, comment.AppID, comment.TableID, comment.RecordID,
		comment.FieldID, comment.ParentID, comment.RootID, comment.AuthorID, comment.Body,
		string(mentions), comment.ResolvedAt, comment.ResolvedBy, comment.DeletedAt,
		comment.CreatedAt, comment.UpdatedAt)
	return err
}

func updateCommentRow(ctx context.Context, q db.Querier, comment Comment) error {
	_, err := q.Exec(ctx, "UPDATE comments SET body=$1, resolved_at=$2, resolved_by=$3, updated_at=$4 "+
		"WHERE id=$5 AND tenant_id=$6",
		comment.Body, comment.ResolvedAt, comment.ResolvedBy, comment.UpdatedAt, comment.ID, comment.TenantID)
	return err
}

func softDeleteComment(ctx context.Context, q db.Querier, tenantID, commentID string, at time.Time) error {
	_, err := q.Exec(ctx, "UPDATE comments SET deleted_at=$1, updated_at=$1 "+
		"WHERE id=$2 AND tenant_id=$3 AND deleted_at IS NULL", at, commentID, tenantID)
	return err
}

// commentByID loads one active comment of a tenant. A comment of another
// tenant and a soft-deleted comment are indistinguishable from a missing one.
func commentByID(ctx context.Context, q db.Querier, tenantID, commentID string) (Comment, error) {
	return scanComment(q.QueryRow(ctx, "SELECT "+commentColumns+" FROM comments "+
		"WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL", commentID, tenantID))
}

// commentByIDForUpdate loads one active comment and locks the row: two
// concurrent edits of the same comment serialize on it.
func commentByIDForUpdate(ctx context.Context, q db.Querier, tenantID, commentID string) (Comment, error) {
	return scanComment(q.QueryRow(ctx, "SELECT "+commentColumns+" FROM comments "+
		"WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL FOR UPDATE", commentID, tenantID))
}

// commentsByRecord lists the active comments of one record in thread order:
// the root comment precedes its replies, and two comments of the same instant
// keep a stable order by id.
func commentsByRecord(ctx context.Context, q db.Querier, tenantID, recordID string, limit, offset int) ([]Comment, error) {
	rows, err := q.Query(ctx, "SELECT "+commentColumns+" FROM comments "+
		"WHERE tenant_id=$1 AND record_id=$2 AND deleted_at IS NULL "+
		"ORDER BY created_at, id LIMIT $3 OFFSET $4", tenantID, recordID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, func(row pgx.Rows) (Comment, error) { return scanComment(row) })
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = make([]Comment, 0)
	}
	return out, nil
}

// countActiveComments counts the active comments of one record, the unit of
// the per-record cap.
func countActiveComments(ctx context.Context, q db.Querier, recordID string) (int64, error) {
	var total int64
	err := q.QueryRow(ctx, "SELECT count(*) FROM comments WHERE record_id=$1 AND deleted_at IS NULL",
		recordID).Scan(&total)
	return total, err
}

// recordTarget is the table and application one record belongs to.
type recordTarget struct {
	TableID string
	AppID   string
}

const recordTargetQuery = "SELECT r.table_id, t.app_id FROM records r JOIN tables t ON t.id = r.table_id " +
	"WHERE r.id=$1 AND r.tenant_id=$2 AND r.deleted_at IS NULL AND t.deleted_at IS NULL"

// recordTargetOf locates the table and application of one record.
func recordTargetOf(ctx context.Context, q db.Querier, tenantID, recordID string) (recordTarget, error) {
	var target recordTarget
	err := q.QueryRow(ctx, recordTargetQuery, recordID, tenantID).Scan(&target.TableID, &target.AppID)
	return target, err
}

// lockRecordTarget is the same lookup with the record row locked. It is the
// serialization point of the per-record cap and of reply creation: a concurrent
// comment write of the same record waits here, so the count it reads is the
// count it inserts into.
func lockRecordTarget(ctx context.Context, q db.Querier, tenantID, recordID string) (recordTarget, error) {
	var target recordTarget
	err := q.QueryRow(ctx, recordTargetQuery+" FOR UPDATE OF r", recordID, tenantID).
		Scan(&target.TableID, &target.AppID)
	return target, err
}

// mentionRow is one stored mention: the principal the author named and whether
// that mention produced a notification. The row is structural, not textual: the
// comment body keeps the plain @ text.
type mentionRow struct {
	ID            string
	CommentID     string
	PrincipalType string
	PrincipalID   string
	Notified      bool
	CreatedAt     time.Time
}

// insertMention appends one mention of a comment.
func insertMention(ctx context.Context, q db.Querier, mention mentionRow) error {
	_, err := q.Exec(ctx, "INSERT INTO mentions (id, comment_id, principal_type, principal_id, notified, created_at) "+
		"VALUES ($1,$2,$3,$4,$5,$6)",
		mention.ID, mention.CommentID, mention.PrincipalType, mention.PrincipalID,
		mention.Notified, mention.CreatedAt)
	return err
}

// fieldExistsInTable reports whether fieldID is an active field of the table.
func fieldExistsInTable(ctx context.Context, q db.Querier, tableID, fieldID string) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM fields WHERE id=$1 AND table_id=$2 "+
		"AND deleted_at IS NULL)", fieldID, tableID).Scan(&exists)
	return exists, err
}
