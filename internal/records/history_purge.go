package records

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

// purgeBatch bounds one delete statement: the retention purge removes the
// expired operations of a table in batches, so a large backlog never holds a
// long lock on the log the live write path appends to.
const purgeBatch = 5_000

// PurgeStats reports one retention purge run.
type PurgeStats struct {
	// Tables is the number of tables that had expired operations.
	Tables int
	// Candidates is how many operations were due before anything was deleted.
	Candidates int64
	// Deleted is how many operations the run removed.
	Deleted int64
}

// purgeTarget is one table whose operation log is due for cleanup.
type purgeTarget struct {
	tableID  string
	tenantID string
	cutoff   time.Time
	count    int64
}

// PurgeOperations deletes the operations older than the effective
// history.retention_days of their tenant. It only ever deletes operations: the
// audit log has its own retention and is never touched here.
//
// The run is idempotent and reports its candidates before deleting them, so an
// operator sees how much history a run is about to drop.
func (s *Service) PurgeOperations(ctx context.Context) (PurgeStats, error) {
	targets, err := s.purgeTargets(ctx)
	if err != nil {
		return PurgeStats{}, err
	}
	stats := PurgeStats{Tables: len(targets)}
	if len(targets) == 0 {
		return stats, nil
	}
	for _, target := range targets {
		stats.Candidates += target.count
	}
	// The pre-delete reading is the alerting point of the job: it says what the
	// run is about to remove, before the rows are gone.
	s.log.InfoContext(ctx, "operations retention purge starting",
		"tables", stats.Tables, "candidates", stats.Candidates)
	for _, target := range targets {
		deleted, err := deleteExpiredOperations(ctx, s.pool, target)
		if err != nil {
			return stats, err
		}
		stats.Deleted += deleted
	}
	s.log.InfoContext(ctx, "operations retention purge finished",
		"tables", stats.Tables, "candidates", stats.Candidates, "deleted", stats.Deleted)
	return stats, nil
}

// purgeTargets resolves the tables with expired operations and how many are due.
func (s *Service) purgeTargets(ctx context.Context) ([]purgeTarget, error) {
	rows, err := s.pool.Query(ctx, "SELECT id, tenant_id FROM tables")
	if _, err := db.One("table", []purgeTarget{}, err); err != nil {
		return nil, err
	}
	defer rows.Close()
	listed, err := db.Collect(rows, func(row pgx.Rows) (purgeTarget, error) {
		var target purgeTarget
		err := row.Scan(&target.tableID, &target.tenantID)
		return target, err
	})
	if _, err := db.One("table", listed, err); err != nil {
		return nil, err
	}
	out := make([]purgeTarget, 0, len(listed))
	for _, target := range listed {
		target.cutoff = s.historyCutoff(target.tenantID)
		count, err := countExpiredOperations(ctx, s.pool, target)
		if err != nil {
			return nil, err
		}
		if count == 0 {
			continue
		}
		target.count = count
		out = append(out, target)
	}
	return out, nil
}

// countExpiredOperations reports how many operations of one table are due.
func countExpiredOperations(ctx context.Context, q db.Querier, target purgeTarget) (int64, error) {
	var count int64
	scanErr := q.QueryRow(ctx, "SELECT count(*) FROM operations WHERE table_id=$1 AND created_at < $2",
		target.tableID, target.cutoff).Scan(&count)
	if _, err := db.One("operation", count, scanErr); err != nil {
		return 0, err
	}
	return count, nil
}

// deleteExpiredOperations deletes the expired operations of one table in
// batches and returns how many rows it removed.
func deleteExpiredOperations(ctx context.Context, q db.Querier, target purgeTarget) (int64, error) {
	const statement = "DELETE FROM operations WHERE table_id=$1 AND seq IN (" +
		"SELECT seq FROM operations WHERE table_id=$1 AND created_at < $2 LIMIT $3)"
	var deleted int64
	for {
		tag, err := q.Exec(ctx, statement, target.tableID, target.cutoff, purgeBatch)
		if _, err := db.One("operation", deleted, err); err != nil {
			return deleted, err
		}
		removed := tag.RowsAffected()
		deleted += removed
		if removed < purgeBatch {
			return deleted, nil
		}
	}
}
