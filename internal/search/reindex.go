package search

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

const (
	// reindexBatch is how many records one rebuild transaction writes. The
	// rebuild commits per batch so a large tenant makes progress instead of one
	// enormous transaction (spec D7.3: 分批提交).
	reindexBatch = 500
)

// Progress reports the progress of one rebuild.
type Progress func(percent int, phase string) error

// ReindexResult is the outcome of one rebuild.
type ReindexResult struct {
	Model   string `json:"model"`
	Tables  int    `json:"tables"`
	Records int    `json:"records"`
}

// Reindex rebuilds the whole index of one tenant from records.data. It is
// idempotent and reentrant: every table is re-derived from the records, so
// running it twice writes the same rows. The stored marker makes searches wait
// (409) until the rebuild finished; a failure leaves the marker in place so the
// index never looks current while it is not (spec D7.3).
func (s *Service) Reindex(ctx context.Context, tenantID, actor, reason string, progress Progress) (result ReindexResult, err error) {
	result.Model = s.tokenizer.Model()
	if tenantID == "" {
		return result, errors.New("search: a tenant is required")
	}
	if progress == nil {
		progress = func(int, string) error { return nil }
	}
	defer func() {
		if err == nil {
			return
		}
		s.log.ErrorContext(ctx, "search rebuild failed", "tenant_id", tenantID, "error", err)
		s.alert.Emit(ctx, ports.AlertEvent{
			TenantID: tenantID, Level: "error", Source: "search.reindex",
			Summary: "the search index rebuild of a tenant failed; searches stay refused until it succeeds",
			Context: map[string]any{"reason": reason, "error": err.Error()},
		})
	}()
	if err = s.setModel(ctx, tenantID, actor, RebuildMarker); err != nil {
		return result, err
	}
	tables, err := s.tenantTables(ctx, tenantID)
	if err != nil {
		return result, err
	}
	result.Tables = len(tables)
	for index, tableID := range tables {
		written, err := s.reindexTable(ctx, tableID, progress)
		if err != nil {
			return result, err
		}
		result.Records += written
		if err := progress(percentOf(index+1, len(tables), 0), "indexing "+tableID); err != nil {
			return result, err
		}
	}
	if err = s.setModel(ctx, tenantID, actor, s.tokenizer.Model()); err != nil {
		return result, err
	}
	if err = s.recordReindexAudit(ctx, tenantID, actor, reason, result); err != nil {
		return result, err
	}
	return result, nil
}

// percentOf bounds one progress percentage: a rebuild reaches 100 only when the
// worker writes the terminal state.
func percentOf(done, total, atLeast int) int {
	if total <= 0 {
		return 99
	}
	percent := (done * 100) / total
	if percent > 99 {
		percent = 99
	}
	if percent < atLeast {
		percent = atLeast
	}
	return percent
}

// tenantTables lists the tables a rebuild has to walk.
func (s *Service) tenantTables(ctx context.Context, tenantID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT t.id FROM tables t JOIN apps a ON a.id = t.app_id
		WHERE t.tenant_id = $1 AND t.deleted_at IS NULL AND a.deleted_at IS NULL ORDER BY t.id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanIDs(rows)
}

// tableFields lists the field definitions of one table (only the id and the type
// matter to the index).
func (s *Service) tableFields(ctx context.Context, tableID string) ([]data.Field, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, type FROM fields
		WHERE table_id = $1 AND deleted_at IS NULL ORDER BY position, id`, tableID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return db.Collect(rows, func(row pgx.Rows) (data.Field, error) {
		var id, kind string
		if err := row.Scan(&id, &kind); err != nil {
			return data.Field{}, err
		}
		return data.Field{ID: id, Type: fieldtype.Type(kind)}, nil
	})
}

// reindexTable drops the index rows of one table and re-derives them from its
// active records, batch by batch.
func (s *Service) reindexTable(ctx context.Context, tableID string, progress Progress) (int, error) {
	fields, err := s.tableFields(ctx, tableID)
	if err != nil {
		return 0, err
	}
	if _, err := s.pool.Exec(ctx, "DELETE FROM record_search WHERE table_id=$1", tableID); err != nil {
		return 0, err
	}
	total, err := s.countRecords(ctx, tableID)
	if err != nil {
		return 0, err
	}
	written := 0
	after := ""
	for {
		batch, err := s.recordBatch(ctx, tableID, after)
		if err != nil {
			return written, err
		}
		if len(batch) == 0 {
			break
		}
		if err := s.writeBatch(ctx, tableID, fields, batch); err != nil {
			return written, err
		}
		written += len(batch)
		after = batch[len(batch)-1].id
		if err := progress(percentOf(written, total, 0), "indexing"); err != nil {
			return written, err
		}
	}
	return written, nil
}

// reindexRow is one record of a rebuild batch.
type reindexRow struct {
	id   string
	data map[string]any
}

// countRecords is the per table progress denominator.
func (s *Service) countRecords(ctx context.Context, tableID string) (int, error) {
	var total int
	err := s.pool.QueryRow(ctx, "SELECT count(*) FROM records WHERE table_id=$1 AND deleted_at IS NULL", tableID).Scan(&total)
	return total, err
}

// recordBatch reads the next keyset page of one table.
func (s *Service) recordBatch(ctx context.Context, tableID, after string) ([]reindexRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, data FROM records
		WHERE table_id = $1 AND deleted_at IS NULL AND id > $2 ORDER BY id LIMIT $3`,
		tableID, after, reindexBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return db.Collect(rows, func(row pgx.Rows) (reindexRow, error) {
		var out reindexRow
		var raw []byte
		if err := row.Scan(&out.id, &raw); err != nil {
			return reindexRow{}, err
		}
		out.data = map[string]any{}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &out.data); err != nil {
				return reindexRow{}, err
			}
		}
		return out, nil
	})
}

// writeBatch indexes one batch in its own transaction.
func (s *Service) writeBatch(ctx context.Context, tableID string, fields []data.Field, batch []reindexRow) error {
	now := s.clock.Now().UTC()
	return db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		for _, row := range batch {
			if err := s.index.IndexRecord(ctx, tx, tableID, row.id, fields, row.data, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// recordReindexAudit stores the search.reindex audit entry of one rebuild.
func (s *Service) recordReindexAudit(ctx context.Context, tenantID, actor, reason string, result ReindexResult) error {
	if actor == "" {
		actor = systemActor
	}
	return db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		return s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: tenantID, ActorID: actor, Action: "search.reindex",
			ResourceType: "search", ResourceID: tenantID,
			After: map[string]any{
				"tenant_id": tenantID, "reason": reason, "model": result.Model,
				"tables": result.Tables, "records": result.Records,
			},
		})
	})
}

// handleRebuildJob is the search_reindex job handler.
func (s *Service) handleRebuildJob(ctx context.Context, run *jobs.Run) (map[string]any, error) {
	reason, _ := run.Job.Params["reason"].(string)
	actor, _ := run.Job.Params["actor_id"].(string)
	result, err := s.Reindex(ctx, run.Job.TenantID, actor, reason, func(percent int, phase string) error {
		return run.Progress(percent, phase)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"model": result.Model, "tables": result.Tables, "records": result.Records}, nil
}
