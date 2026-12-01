package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

const (
	// reindexBatch is how many records one rebuild transaction reads and writes.
	// The rebuild commits per batch so a large tenant makes progress instead of one
	// enormous transaction (spec D7.3: 分批提交), and the batch bounds the memory a
	// rebuild holds to one page instead of one table.
	reindexBatch = 500
)

// Progress reports the progress of one rebuild.
type Progress func(percent int, phase string) error

// ReindexResult is the outcome of one rebuild.
type ReindexResult struct {
	Model   string `json:"model"`
	Tables  int    `json:"tables"`
	Records int    `json:"records"`
	// Missing is how many records the rebuilt index still lacks, the last guard
	// of the rebuild: only a rebuild with no gap may be declared current.
	Missing int `json:"missing"`
}

// reindexPageSQL reads one keyset page of a table for a rebuild. FOR SHARE holds
// the records it read until the batch is indexed: a write that commits while the
// rebuild walks then either precedes the read (the batch indexes its value) or
// waits for the batch (its own index rows win after it), so the tokens of the
// batch can never overwrite a newer write (spec D10: 版本水位，不用 advisory lock).
const reindexPageSQL = `SELECT id, data FROM records
	WHERE table_id = $1 AND deleted_at IS NULL AND id > $2
	ORDER BY id LIMIT $3 FOR SHARE`

// reindexChangedSQL is the replay page: the records written at or after the
// watermark of the table. The keyset walk pages by id, so a record that becomes
// visible behind the cursor after the walk passed it is only reachable this way.
const reindexChangedSQL = `SELECT id, data FROM records
	WHERE table_id = $1 AND deleted_at IS NULL AND id > $2 AND updated_at >= $4
	ORDER BY id LIMIT $3 FOR SHARE`

// reindexGapSQL lists the live records of one table that carry no index row at
// all. The wrap-up verification tokenizes them to tell a legitimately empty
// record (no text value, no token) from a record the rebuild missed.
const reindexGapSQL = `SELECT r.id, r.data FROM records r
	WHERE r.table_id = $1 AND r.deleted_at IS NULL AND r.id > $2
	AND NOT EXISTS (SELECT 1 FROM record_search rs
		WHERE rs.table_id = r.table_id AND rs.record_id = r.id)
	ORDER BY r.id LIMIT $3`

// lockTableSQL is the table row lock every record write takes before it touches
// a record. The rebuild takes the same lock first in every batch, so the batch
// and a write cannot hold each other in half a lock cycle.
const lockTableSQL = `SELECT 1 FROM tables WHERE id = $1 FOR KEY SHARE`

// Reindex rebuilds the whole index of one tenant from records.data. It is
// idempotent and reentrant: every table is re-derived from the records, so
// running it twice writes the same rows. The stored marker makes searches wait
// (409) until the rebuild finished; a failure leaves the marker in place so the
// index never looks current while it is not (spec D7.3).
//
// The rebuild is isolated from the write path twice over (spec D10): each batch
// reads and indexes in one transaction that holds the rows it read, and the rows
// written after the watermark of the table are replayed at the end. Before the
// model is set current the rebuild counts the records that still carry no index
// row; a gap keeps the marker and fails the rebuild instead of publishing an
// index that misses records.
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
		s.log.ErrorContext(ctx, "search rebuild failed", "tenant_id", tenantID, "missing", result.Missing, "error", err)
		event := map[string]any{"reason": reason, "error": err.Error()}
		if result.Missing > 0 {
			event["missing"] = result.Missing
		}
		s.alert.Emit(ctx, ports.AlertEvent{
			TenantID: tenantID, Level: "error", Source: "search.reindex",
			Summary: "the search index rebuild of a tenant failed; searches stay refused until it succeeds",
			Context: event,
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
	if err := progress(percentOf(len(tables), len(tables), 0), "verifying"); err != nil {
		return result, err
	}
	missing, err := s.countGaps(ctx, tables)
	if err != nil {
		return result, err
	}
	result.Missing = missing
	if missing > 0 {
		return result, fmt.Errorf("search: the rebuilt index of tenant %s still misses %d records", tenantID, missing)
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
// active records, batch by batch, then replays the rows written while it walked.
func (s *Service) reindexTable(ctx context.Context, tableID string, progress Progress) (int, error) {
	fields, err := s.tableFields(ctx, tableID)
	if err != nil {
		return 0, err
	}
	watermark, err := s.writeWatermark(ctx, tableID)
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
	written, after := 0, ""
	for {
		indexed, next, err := s.indexPage(ctx, reindexPageSQL, tableID, fields, after, nil)
		if err != nil {
			return written, err
		}
		written += indexed
		if next == "" {
			break
		}
		after = next
		if err := progress(percentOf(written, total, 0), "indexing"); err != nil {
			return written, err
		}
	}
	replayed, err := s.replayPages(ctx, tableID, fields, watermark)
	if err != nil {
		return written, err
	}
	if replayed > 0 {
		s.log.InfoContext(ctx, "search rebuild replayed records written during the walk",
			"table_id", tableID, "records", replayed)
	}
	return written, nil
}

// writeWatermark is the newest write of one table visible before the walk: every
// record written after it is replayed, because the keyset walk may already have
// passed its id (spec D10: 版本水位).
func (s *Service) writeWatermark(ctx context.Context, tableID string) (time.Time, error) {
	var at *time.Time
	err := s.pool.QueryRow(ctx,
		"SELECT max(updated_at) FROM records WHERE table_id=$1 AND deleted_at IS NULL", tableID).Scan(&at)
	if err != nil {
		return time.Time{}, err
	}
	if at == nil {
		return time.Time{}, nil
	}
	return *at, nil
}

// reindexRow is one record of a rebuild batch.
type reindexRow struct {
	id   string
	data map[string]any
}

// scanReindexRow decodes one record row of a rebuild page.
func scanReindexRow(row pgx.Rows) (reindexRow, error) {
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
}

// indexPage reads and indexes the next keyset page of one table in a single
// transaction. Reading and writing in one transaction is the isolation of the
// rebuild: the page holds a share lock on the rows it read until it commits, so
// a write either commits before the read or waits for the batch.
//
// The batch takes the table row lock the write path takes first, in the same
// order, so a batch and a write can never wait for each other.
func (s *Service) indexPage(ctx context.Context, statement, tableID string, fields []data.Field,
	after string, since *time.Time) (int, string, error) {
	args := []any{tableID, after, reindexBatch}
	if since != nil {
		args = append(args, *since)
	}
	at := s.clock.Now().UTC()
	written, next := 0, ""
	err := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, lockTableSQL, tableID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, statement, args...)
		if err != nil {
			return err
		}
		batch, err := db.Collect(rows, scanReindexRow)
		rows.Close()
		if err != nil {
			return err
		}
		for _, row := range batch {
			if err := s.index.IndexRecord(ctx, tx, tableID, row.id, fields, row.data, at); err != nil {
				return err
			}
		}
		written = len(batch)
		if written > 0 {
			next = batch[written-1].id
		}
		return nil
	})
	if err != nil {
		return 0, "", err
	}
	return written, next, nil
}

// replayPages re-indexes the records written at or after the watermark of a
// table, one batch at a time, so a record the keyset walk never reached still
// ends up indexed.
func (s *Service) replayPages(ctx context.Context, tableID string, fields []data.Field, watermark time.Time) (int, error) {
	if watermark.IsZero() {
		return 0, nil
	}
	total, after := 0, ""
	for {
		indexed, next, err := s.indexPage(ctx, reindexChangedSQL, tableID, fields, after, &watermark)
		if err != nil {
			return total, err
		}
		total += indexed
		if next == "" {
			return total, nil
		}
		after = next
	}
}

// countRecords is the per table progress denominator.
func (s *Service) countRecords(ctx context.Context, tableID string) (int, error) {
	var total int
	err := s.pool.QueryRow(ctx, "SELECT count(*) FROM records WHERE table_id=$1 AND deleted_at IS NULL", tableID).Scan(&total)
	return total, err
}

// countGaps counts the live records of the rebuilt tables that carry an indexable
// value but no index row. It is the wrap-up guard: only a rebuild without a gap
// may set the model current (spec D10: 收尾前校验).
func (s *Service) countGaps(ctx context.Context, tables []string) (int, error) {
	gaps := 0
	for _, tableID := range tables {
		fields, err := s.tableFields(ctx, tableID)
		if err != nil {
			return 0, err
		}
		indexed := make([]data.Field, 0, len(fields))
		for _, field := range fields {
			if IndexedType(field.Type) {
				indexed = append(indexed, field)
			}
		}
		if len(indexed) == 0 {
			continue
		}
		after := ""
		for {
			found, next, err := s.gapPage(ctx, tableID, indexed, after)
			if err != nil {
				return 0, err
			}
			gaps += found
			if next == "" {
				break
			}
			after = next
		}
	}
	return gaps, nil
}

// gapPage counts the missing rows of one keyset page of records without an index
// row.
func (s *Service) gapPage(ctx context.Context, tableID string, fields []data.Field, after string) (int, string, error) {
	rows, err := s.pool.Query(ctx, reindexGapSQL, tableID, after, reindexBatch)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	batch, err := db.Collect(rows, scanReindexRow)
	if err != nil {
		return 0, "", err
	}
	gaps := 0
	for _, row := range batch {
		if s.needsRows(fields, row.data) {
			gaps++
		}
	}
	if len(batch) < reindexBatch {
		return gaps, "", nil
	}
	return gaps, batch[len(batch)-1].id, nil
}

// needsRows reports whether indexing one record would write at least one row.
// The token test is the one IndexRecord applies, so a record whose indexed cells
// carry no token (no value at all, only punctuation) is not a gap.
func (s *Service) needsRows(fields []data.Field, cellData map[string]any) bool {
	for _, field := range fields {
		text, _ := cellData[field.ID].(string)
		if len(s.tokenizer.Tokens(text)) > 0 {
			return true
		}
	}
	return false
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
				"tables": result.Tables, "records": result.Records, "missing": result.Missing,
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
	return map[string]any{"model": result.Model, "tables": result.Tables, "records": result.Records, "missing": result.Missing}, nil
}
