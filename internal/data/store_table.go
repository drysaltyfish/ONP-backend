package data

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

const tableColumns = "id, tenant_id, app_id, name, seq, auto_number_seq, record_count, field_count, created_at, updated_at, deleted_at"

func scanTable(row rowScanner) (Table, error) {
	var table Table
	if err := row.Scan(&table.ID, &table.TenantID, &table.AppID, &table.Name, &table.Seq,
		&table.AutoNumberSeq, &table.RecordCount, &table.FieldCount,
		&table.CreatedAt, &table.UpdatedAt, &table.DeletedAt); err != nil {
		return Table{}, err
	}
	return table, nil
}

func insertTable(ctx context.Context, q db.Querier, table Table) error {
	_, err := q.Exec(ctx, "INSERT INTO tables ("+tableColumns+") VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)",
		table.ID, table.TenantID, table.AppID, table.Name, table.Seq, table.AutoNumberSeq,
		table.RecordCount, table.FieldCount, table.CreatedAt, table.UpdatedAt, table.DeletedAt)
	return err
}

func tableByID(ctx context.Context, q db.Querier, tenantID, tableID string, includeDeleted bool) (Table, error) {
	query := "SELECT " + tableColumns + " FROM tables WHERE id=$1 AND tenant_id=$2"
	if !includeDeleted {
		query += " AND deleted_at IS NULL"
	}
	return scanTable(q.QueryRow(ctx, query, tableID, tenantID))
}

func tableForUpdate(ctx context.Context, q db.Querier, tenantID, tableID string, includeDeleted bool) (Table, error) {
	query := "SELECT " + tableColumns + " FROM tables WHERE id=$1 AND tenant_id=$2"
	if !includeDeleted {
		query += " AND deleted_at IS NULL"
	}
	query += " FOR UPDATE"
	return scanTable(q.QueryRow(ctx, query, tableID, tenantID))
}

func tablesByApp(ctx context.Context, q db.Querier, tenantID, appID string) ([]Table, error) {
	rows, err := q.Query(ctx, "SELECT "+tableColumns+" FROM tables "+
		"WHERE tenant_id=$1 AND app_id=$2 AND deleted_at IS NULL ORDER BY created_at, id", tenantID, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, func(r pgx.Rows) (Table, error) {
		return scanTable(r)
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

// countActiveTables counts the tables of a tenant, the unit of the
// limit.table_count key.
func countActiveTables(ctx context.Context, q db.Querier, tenantID string) (int64, error) {
	var total int64
	err := q.QueryRow(ctx, "SELECT count(*) FROM tables WHERE tenant_id=$1 AND deleted_at IS NULL", tenantID).Scan(&total)
	return total, err
}

func updateTable(ctx context.Context, q db.Querier, table Table) error {
	_, err := q.Exec(ctx, "UPDATE tables SET name=$1, updated_at=$2 WHERE id=$3 AND tenant_id=$4",
		table.Name, table.UpdatedAt, table.ID, table.TenantID)
	return err
}

func softDeleteTable(ctx context.Context, q db.Querier, tenantID, tableID string, at time.Time) error {
	_, err := q.Exec(ctx, "UPDATE tables SET deleted_at=$1, updated_at=$1 WHERE id=$2 AND tenant_id=$3 AND deleted_at IS NULL",
		at, tableID, tenantID)
	return err
}

func restoreTableRow(ctx context.Context, q db.Querier, tenantID, tableID string, at time.Time) error {
	_, err := q.Exec(ctx, "UPDATE tables SET deleted_at=NULL, updated_at=$1 WHERE id=$2 AND tenant_id=$3", at, tableID, tenantID)
	return err
}

// adjustFieldCount applies a delta to the stored active user-field counter and
// returns the new value. The caller holds the table row lock.
func adjustFieldCount(ctx context.Context, q db.Querier, tableID string, delta int) (int, error) {
	var count int
	err := q.QueryRow(ctx, "UPDATE tables SET field_count = field_count + $1 WHERE id=$2 RETURNING field_count",
		delta, tableID).Scan(&count)
	return count, err
}

func expiredTableIDs(ctx context.Context, q db.Querier, cutoff time.Time) ([]string, error) {
	rows, err := q.Query(ctx, "SELECT id FROM tables WHERE deleted_at IS NOT NULL AND deleted_at < $1", cutoff)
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

func deleteTableRow(ctx context.Context, q db.Querier, tableID string) error {
	_, err := q.Exec(ctx, "DELETE FROM tables WHERE id=$1", tableID)
	return err
}
