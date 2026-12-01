package link

import (
	"context"
	"log/slog"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5/pgxpool"
)

// repairBatch bounds how many mismatched cells one statement repairs. A large
// table is repaired in batches so the task never holds one long transaction.
const repairBatch = 500

// Repairer keeps the derived relation snapshot in step with the edge table. The
// write path derives both in one transaction, so a difference only appears after
// a manual edit, a restored backup or a bug; the task repairs the snapshot from
// the edges (the source of truth) and alerts how many cells it fixed.
type Repairer struct {
	pool  *pgxpool.Pool
	alert ports.AlertSink
	log   *slog.Logger
}

// RepairDeps is the composition input of the repair task.
type RepairDeps struct {
	Pool  *pgxpool.Pool
	Alert ports.AlertSink
	Log   *slog.Logger
}

// NewRepairer builds the relation repair task.
func NewRepairer(d RepairDeps) *Repairer {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	alert := d.Alert
	if alert == nil {
		alert = ports.LogAlert{Log: log}
	}
	return &Repairer{pool: d.Pool, alert: alert, log: log}
}

// RepairStats reports one run of the task.
type RepairStats struct {
	// Fields is the number of relation fields the run inspected.
	Fields int64
	// Repaired is the number of cells whose derived value was rewritten.
	Repaired int64
}

// Run repairs every relation cell whose stored value disagrees with its edges.
// It is idempotent: a consistent table produces no update and no alert.
func (r *Repairer) Run(ctx context.Context) (RepairStats, error) {
	fields, err := r.relationFields(ctx)
	if err != nil {
		return RepairStats{}, err
	}
	stats := RepairStats{Fields: int64(len(fields))}
	repairedByTenant := map[string]int64{}
	for _, field := range fields {
		repaired, err := r.repairField(ctx, field)
		if err != nil {
			return stats, err
		}
		stats.Repaired += repaired
		if repaired > 0 {
			repairedByTenant[field.tenantID] += repaired
		}
	}
	for tenantID, repaired := range repairedByTenant {
		r.alert.Emit(ctx, ports.AlertEvent{
			TenantID: tenantID,
			Level:    "warning",
			Source:   "link.repair",
			Summary:  "relation snapshots disagreed with the edge table and were repaired",
			Context:  map[string]any{"repaired": repaired},
		})
	}
	if stats.Repaired > 0 {
		r.log.WarnContext(ctx, "relation snapshots repaired", "cells", stats.Repaired, "fields", stats.Fields)
	}
	return stats, nil
}

// relationFieldRow is one relation field the task inspects.
type relationFieldRow struct {
	tenantID string
	tableID  string
	fieldID  string
	multiple bool
}

// relationFields lists the relation fields of every live table.
func (r *Repairer) relationFields(ctx context.Context) ([]relationFieldRow, error) {
	rows, err := r.pool.Query(ctx,
		"SELECT t.tenant_id, f.table_id, f.id, f.type FROM fields f "+
			"JOIN tables t ON t.id = f.table_id JOIN apps a ON a.id = t.app_id "+
			"WHERE f.deleted_at IS NULL AND t.deleted_at IS NULL AND a.deleted_at IS NULL "+
			"AND f.type IN ($1, $2) ORDER BY f.table_id, f.id",
		string(fieldtype.Link), string(fieldtype.DuplexLink))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]relationFieldRow, 0, 4)
	for rows.Next() {
		var row relationFieldRow
		var fieldType string
		if err := rows.Scan(&row.tenantID, &row.tableID, &row.fieldID, &fieldType); err != nil {
			return nil, err
		}
		row.multiple = fieldType == string(fieldtype.DuplexLink)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// repairField repairs one field in batches until it finds no more differences.
func (r *Repairer) repairField(ctx context.Context, field relationFieldRow) (int64, error) {
	statement := repairSingleSQL
	if field.multiple {
		statement = repairMultiSQL
	}
	var total int64
	for {
		rows, err := r.pool.Query(ctx, statement, field.tableID, field.fieldID, repairBatch)
		if err != nil {
			return total, err
		}
		var repaired int64
		for rows.Next() {
			var recordID string
			if err := rows.Scan(&recordID); err != nil {
				rows.Close()
				return total, err
			}
			repaired++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return total, err
		}
		rows.Close()
		total += repaired
		if repaired < repairBatch {
			return total, nil
		}
	}
}

// repairMultiSQL rewrites the multi-value cells of one field whose stored array
// differs from the array the edges spell. The edge table is the source of truth,
// so the stored value is replaced, never merged.
const repairMultiSQL = `
WITH edges AS (
    SELECT record_id, jsonb_agg(target_record_id ORDER BY target_record_id) AS ids
    FROM record_links
    WHERE table_id = $1 AND field_id = $2 AND deleted_at IS NULL
    GROUP BY record_id
), mismatch AS (
    SELECT r.id, COALESCE(e.ids, '[]'::jsonb) AS ids
    FROM records r
    LEFT JOIN edges e ON e.record_id = r.id
    WHERE r.table_id = $1
      AND COALESCE(e.ids, '[]'::jsonb) IS DISTINCT FROM
          COALESCE(CASE WHEN jsonb_typeof(r.data -> $2) = 'array' THEN r.data -> $2 END, '[]'::jsonb)
    LIMIT $3
)
UPDATE records r
SET data = CASE WHEN m.ids = '[]'::jsonb THEN r.data - $2
               ELSE jsonb_set(r.data, ARRAY[$2], m.ids, true) END
FROM mismatch m
WHERE r.table_id = $1 AND r.id = m.id
RETURNING r.id`

// repairSingleSQL rewrites the single-value cells of one field whose stored id
// differs from the edge.
const repairSingleSQL = `
WITH edges AS (
    SELECT record_id, min(target_record_id) AS target
    FROM record_links
    WHERE table_id = $1 AND field_id = $2 AND deleted_at IS NULL
    GROUP BY record_id
), mismatch AS (
    SELECT r.id, e.target
    FROM records r
    LEFT JOIN edges e ON e.record_id = r.id
    WHERE r.table_id = $1
      AND COALESCE(r.data ->> $2, '') IS DISTINCT FROM COALESCE(e.target, '')
    LIMIT $3
)
UPDATE records r
SET data = CASE WHEN m.target IS NULL THEN r.data - $2
               ELSE jsonb_set(r.data, ARRAY[$2], to_jsonb(m.target), true) END
FROM mismatch m
WHERE r.table_id = $1 AND r.id = m.id
RETURNING r.id`
