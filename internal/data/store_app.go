package data

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

const appColumns = "id, tenant_id, name, description, created_at, updated_at, deleted_at"

type rowScanner interface{ Scan(dest ...any) error }

func scanApp(row rowScanner) (App, error) {
	var app App
	if err := row.Scan(&app.ID, &app.TenantID, &app.Name, &app.Description,
		&app.CreatedAt, &app.UpdatedAt, &app.DeletedAt); err != nil {
		return App{}, err
	}
	return app, nil
}

func insertApp(ctx context.Context, q db.Querier, app App) error {
	_, err := q.Exec(ctx, "INSERT INTO apps ("+appColumns+") VALUES ($1,$2,$3,$4,$5,$6,$7)",
		app.ID, app.TenantID, app.Name, nullText(app.Description),
		app.CreatedAt, app.UpdatedAt, app.DeletedAt)
	return err
}

// appByID loads one app. includeDeleted selects soft-deleted rows too, which
// only the restore path needs.
func appByID(ctx context.Context, q db.Querier, tenantID, appID string, includeDeleted bool) (App, error) {
	query := "SELECT " + appColumns + " FROM apps WHERE id=$1 AND tenant_id=$2"
	if !includeDeleted {
		query += " AND deleted_at IS NULL"
	}
	return scanApp(q.QueryRow(ctx, query, appID, tenantID))
}

func appForUpdate(ctx context.Context, q db.Querier, tenantID, appID string, includeDeleted bool) (App, error) {
	query := "SELECT " + appColumns + " FROM apps WHERE id=$1 AND tenant_id=$2"
	if !includeDeleted {
		query += " AND deleted_at IS NULL"
	}
	query += " FOR UPDATE"
	return scanApp(q.QueryRow(ctx, query, appID, tenantID))
}

// appsByIDs lists the active apps among the given IDs, in creation order.
func appsByIDs(ctx context.Context, q db.Querier, tenantID string, ids []string, limit, offset int) ([]App, error) {
	rows, err := q.Query(ctx, "SELECT "+appColumns+" FROM apps "+
		"WHERE tenant_id=$1 AND deleted_at IS NULL AND id = ANY($2) "+
		"ORDER BY created_at, id LIMIT $3 OFFSET $4", tenantID, ids, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, func(r pgx.Rows) (App, error) {
		return scanApp(r)
	})
	if err != nil {
		return nil, err
	}

	if out == nil {
		out = make([]App, 0, len(ids))
	}

	return out, nil
}

func countAppsByIDs(ctx context.Context, q db.Querier, tenantID string, ids []string) (int, error) {
	var total int
	err := q.QueryRow(ctx, "SELECT count(*) FROM apps "+
		"WHERE tenant_id=$1 AND deleted_at IS NULL AND id = ANY($2)", tenantID, ids).Scan(&total)
	return total, err
}

func countActiveApps(ctx context.Context, q db.Querier, tenantID string) (int64, error) {
	var total int64
	err := q.QueryRow(ctx, "SELECT count(*) FROM apps WHERE tenant_id=$1 AND deleted_at IS NULL", tenantID).Scan(&total)
	return total, err
}

func updateApp(ctx context.Context, q db.Querier, app App) error {
	_, err := q.Exec(ctx, "UPDATE apps SET name=$1, description=$2, updated_at=$3 WHERE id=$4 AND tenant_id=$5",
		app.Name, nullText(app.Description), app.UpdatedAt, app.ID, app.TenantID)
	return err
}

func softDeleteApp(ctx context.Context, q db.Querier, tenantID, appID string, at time.Time) error {
	_, err := q.Exec(ctx, "UPDATE apps SET deleted_at=$1, updated_at=$1 WHERE id=$2 AND tenant_id=$3 AND deleted_at IS NULL",
		at, appID, tenantID)
	return err
}

func restoreAppRow(ctx context.Context, q db.Querier, tenantID, appID string, at time.Time) error {
	_, err := q.Exec(ctx, "UPDATE apps SET deleted_at=NULL, updated_at=$1 WHERE id=$2 AND tenant_id=$3",
		at, appID, tenantID)
	return err
}

// appExists reports whether the app exists for the tenant, deleted or not.
func appExists(ctx context.Context, q db.Querier, tenantID, appID string) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM apps WHERE id=$1 AND tenant_id=$2)", appID, tenantID).Scan(&exists)
	return exists, err
}

// expiredAppIDs lists apps soft-deleted before the cutoff.
func expiredAppIDs(ctx context.Context, q db.Querier, cutoff time.Time) ([]string, error) {
	rows, err := q.Query(ctx, "SELECT id FROM apps WHERE deleted_at IS NOT NULL AND deleted_at < $1", cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids, err := db.Collect(rows, func(r pgx.Rows) (string, error) {
		var id string
		err := r.Scan(&id)
		return id, err
	})
	if err != nil {
		return nil, err
	}

	return ids, nil
}

func deleteAppRow(ctx context.Context, q db.Querier, appID string) error {
	_, err := q.Exec(ctx, "DELETE FROM apps WHERE id=$1", appID)
	return err
}

var _ = pgx.ErrNoRows
