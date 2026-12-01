package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type auditRow struct {
	ID           string
	TenantID     string
	ActorID      string
	Action       string
	ResourceType string
	ResourceID   string
	Before       json.RawMessage
	After        json.RawMessage
	RequestID    string
	At           time.Time
}

func insertAudit(ctx context.Context, tx pgx.Tx, row auditRow) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO audit_logs
			(id, tenant_id, actor_id, action, resource_type, resource_id,
			 before_summary, after_summary, request_id, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8::jsonb, $9, $10)`,
		row.ID, nullableText(row.TenantID), nullableText(row.ActorID), row.Action,
		row.ResourceType, row.ResourceID, jsonParam(row.Before), jsonParam(row.After),
		row.RequestID, row.At.UTC())
	return err
}

func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func jsonParam(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return string(raw)
}

func purgeBefore(ctx context.Context, pool *pgxpool.Pool, cutoff time.Time, batch int) (int, error) {
	var removed int
	err := pool.QueryRow(ctx, "SELECT audit_purge_before($1, $2)", cutoff.UTC(), batch).Scan(&removed)
	return removed, err
}

// ListAudit returns one page of audit rows. It takes the resolved pagination
// form and returns the shared page envelope, so the slice declares neither a
// request shape nor a response wrapper of its own.
func (s *Service) ListAudit(ctx context.Context, f Filter, form pagination.Form) (pagination.Page[Entry], error) {
	return listAudit(ctx, s.pool, s.codec, f, form)
}

// auditWhere renders the shared filter and appends to args.
func auditWhere(f Filter, args []any) (string, []any) {
	where := "WHERE 1 = 1"
	add := func(column string, value any) {
		args = append(args, value)
		where += fmt.Sprintf(" AND %s = $%d", column, len(args))
	}
	if f.TenantID != "" {
		add("tenant_id", f.TenantID)
	}
	if f.ActorID != "" {
		add("actor_id", f.ActorID)
	}
	if f.ResourceType != "" {
		add("resource_type", f.ResourceType)
	}
	if f.Action != "" {
		add("action", f.Action)
	}
	if !f.From.IsZero() {
		args = append(args, f.From.UTC())
		where += fmt.Sprintf(" AND created_at >= $%d", len(args))
	}
	if !f.To.IsZero() {
		args = append(args, f.To.UTC())
		where += fmt.Sprintf(" AND created_at <= $%d", len(args))
	}
	return where, args
}

func listAudit(ctx context.Context, pool *pgxpool.Pool, codec pagination.Codec, f Filter, form pagination.Form) (pagination.Page[Entry], error) {
	limit := form.Limit
	if limit <= 0 {
		limit = pagination.DefaultSize
	}
	where, args := auditWhere(f, nil)

	if form.Keyset {
		at, id, err := decodeAuditCursor(codec, form.Cursor)
		if err != nil {
			return pagination.Page[Entry]{}, err
		}
		cursorWhere := where
		if !at.IsZero() {
			args = append(args, at, id)
			cursorWhere = fmt.Sprintf("%s AND (created_at, id) < ($%d, $%d)", where, len(args)-1, len(args))
		}
		items, err := queryAudit(ctx, pool, cursorWhere, args, limit+1, 0)
		if err != nil {
			return pagination.Page[Entry]{}, err
		}
		next := ""
		if len(items) > limit {
			last := items[limit-1]
			encoded, err := encodeAuditCursor(codec, last.At, last.ID)
			if err != nil {
				return pagination.Page[Entry]{}, err
			}
			next = encoded
			items = items[:limit]
		}
		return pagination.NewKeysetPage(items, next, next != ""), nil
	}

	// The count is a read of one row, so it classifies through db.One like every
	// other single-row read: a database failure becomes internal.error here
	// instead of reaching the caller as a raw driver error. A count query always
	// returns one row, so the 404 branch of db.One is unreachable.
	var total int
	rowErr := pool.QueryRow(ctx, "SELECT count(*) FROM audit_logs "+where, args...).Scan(&total)
	if _, err := db.One("audit", total, rowErr); err != nil {
		return pagination.Page[Entry]{}, err
	}
	items, err := queryAudit(ctx, pool, where, args, limit, form.OffsetValue())
	if err != nil {
		return pagination.Page[Entry]{}, err
	}
	return pagination.NewOffsetPage(items, total), nil
}

func queryAudit(ctx context.Context, pool *pgxpool.Pool, where string, args []any, limit, offset int) ([]Entry, error) {
	query := `
		SELECT id, COALESCE(tenant_id, ''), COALESCE(actor_id, ''), action, resource_type,
		       resource_id, before_summary, after_summary, request_id, created_at
		  FROM audit_logs ` + where + `
		 ORDER BY created_at DESC, id DESC
		 LIMIT $` + fmt.Sprint(len(args)+1) + ` OFFSET $` + fmt.Sprint(len(args)+2)
	rows, err := pool.Query(ctx, query, append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, err := db.Collect(rows, func(row pgx.Rows) (Entry, error) {
		var item Entry
		if err := row.Scan(&item.ID, &item.TenantID, &item.ActorID, &item.Action,
			&item.ResourceType, &item.ResourceID, &item.Before, &item.After,
			&item.RequestID, &item.At); err != nil {
			return Entry{}, err
		}
		return item, nil
	})
	if err != nil {
		return nil, err
	}
	if items == nil {
		// An empty page stays an empty JSON array, not null.
		items = []Entry{}
	}
	return items, nil
}
