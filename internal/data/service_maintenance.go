package data

import (
	"context"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/errs"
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PurgeStats{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cutoff := s.restoreDeadline()
	stats := PurgeStats{}

	fields, err := deleteExpiredFieldArchives(ctx, tx, cutoff)
	if err != nil {
		return PurgeStats{}, errs.Internal(err)
	}
	stats.Fields = fields

	tableIDs, err := expiredTableIDs(ctx, tx, cutoff)
	if err != nil {
		return PurgeStats{}, errs.Internal(err)
	}
	if len(tableIDs) > 0 {
		if _, err := tx.Exec(ctx, "DELETE FROM role_bindings WHERE resource_type='table' AND resource_id = ANY($1)", tableIDs); err != nil {
			return PurgeStats{}, errs.Internal(err)
		}
		tag, err := tx.Exec(ctx, "DELETE FROM tables WHERE id = ANY($1)", tableIDs)
		if err != nil {
			return PurgeStats{}, errs.Internal(err)
		}
		stats.Tables = tag.RowsAffected()
	}

	appIDs, err := expiredAppIDs(ctx, tx, cutoff)
	if err != nil {
		return PurgeStats{}, errs.Internal(err)
	}
	if len(appIDs) > 0 {
		if _, err := tx.Exec(ctx, "DELETE FROM role_bindings WHERE app_id = ANY($1)", appIDs); err != nil {
			return PurgeStats{}, errs.Internal(err)
		}
		if _, err := tx.Exec(ctx, "DELETE FROM roles WHERE app_id = ANY($1)", appIDs); err != nil {
			return PurgeStats{}, errs.Internal(err)
		}
		tag, err := tx.Exec(ctx, "DELETE FROM apps WHERE id = ANY($1)", appIDs)
		if err != nil {
			return PurgeStats{}, errs.Internal(err)
		}
		stats.Apps = tag.RowsAffected()
	}

	if err := tx.Commit(ctx); err != nil {
		return PurgeStats{}, errs.Internal(err)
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
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM apps WHERE tenant_id=$1 AND deleted_at IS NULL", tenantID).
		Scan(&usage.Apps); err != nil {
		return usage, errs.Internal(err)
	}
	if err := s.pool.QueryRow(ctx, "SELECT count(*), COALESCE(sum(record_count),0) FROM tables "+
		"WHERE tenant_id=$1 AND deleted_at IS NULL", tenantID).Scan(&usage.Tables, &usage.Records); err != nil {
		return usage, errs.Internal(err)
	}
	return usage, nil
}
