package data

import (
	"context"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

// PurgeStats reports what one retention run physically removed.
type PurgeStats struct {
	Apps   int64
	Tables int64
	Fields int64
}

// PurgeExpired physically removes everything deleted longer than the restore
// window ago: field archives, tables with their fields, records and unique
// values, and applications with their roles and bindings. The root
// composition schedules it daily; it is safe to run concurrently.
func (s *Service) PurgeExpired(ctx context.Context) (PurgeStats, error) {
	stats := PurgeStats{}
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		cutoff := s.restoreDeadline()

		fields, fieldErr := deleteExpiredFieldArchives(ctx, tx, cutoff)
		fields, fieldErr = db.One("field", fields, fieldErr)
		if fieldErr != nil {
			return fieldErr
		}
		stats.Fields = fields

		tableIDs, tableErr := expiredTableIDs(ctx, tx, cutoff)
		tableIDs, tableErr = db.One("table", tableIDs, tableErr)
		if tableErr != nil {
			return tableErr
		}
		// The purge hook drops the rows of other slices that reference the tables
		// about to disappear (ticket 02 removes the relation edges that point at
		// them) and runs even when nothing expired, so orphaned rows are cleaned
		// by the same daily task.
		if err := s.hooks.purgeRelations(ctx, tx, tableIDs); err != nil {
			return err
		}
		if len(tableIDs) > 0 {
			if _, err := tx.Exec(ctx, "DELETE FROM role_bindings WHERE resource_type='table' AND resource_id = ANY($1)", tableIDs); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, "DELETE FROM tables WHERE id = ANY($1)", tableIDs)
			if err != nil {
				return err
			}
			stats.Tables = tag.RowsAffected()
		}

		appIDs, appErr := expiredAppIDs(ctx, tx, cutoff)
		appIDs, appErr = db.One("app", appIDs, appErr)
		if appErr != nil {
			return appErr
		}
		if len(appIDs) > 0 {
			if _, err := tx.Exec(ctx, "DELETE FROM role_bindings WHERE app_id = ANY($1)", appIDs); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "DELETE FROM roles WHERE app_id = ANY($1)", appIDs); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, "DELETE FROM apps WHERE id = ANY($1)", appIDs)
			if err != nil {
				return err
			}
			stats.Apps = tag.RowsAffected()
		}

		return nil
	})
	stats, err := db.One("app", stats, txErr)
	if err != nil {
		return PurgeStats{}, err
	}
	return stats, nil
}

// Usage implements configsvc.UsageProvider with the counters this slice owns:
// active applications, active tables and the active record count maintained on
// tables. Collaboration connections come from the collaboration slice.
func (s *Service) Usage(ctx context.Context, tenantID string) (configsvc.Usage, error) {
	usage := configsvc.Usage{}
	if tenantID == "" {
		return usage, nil
	}
	appsErr := s.pool.QueryRow(ctx, "SELECT count(*) FROM apps WHERE tenant_id=$1 AND deleted_at IS NULL", tenantID).
		Scan(&usage.Apps)
	if _, err := db.One("usage", usage.Apps, appsErr); err != nil {
		return usage, err
	}
	tablesErr := s.pool.QueryRow(ctx, "SELECT count(*), COALESCE(sum(record_count),0) FROM tables "+
		"WHERE tenant_id=$1 AND deleted_at IS NULL", tenantID).Scan(&usage.Tables, &usage.Records)
	if _, err := db.One("usage", usage.Tables, tablesErr); err != nil {
		return usage, err
	}
	return usage, nil
}
