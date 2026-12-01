package link

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5"
)

// Maintainer keeps the relation edge table and the derived records.data snapshot
// in step inside the write transaction: it writes and deletes the edges of the
// touched relation fields, derives the stored value from the edges and refreshes
// the other side of a bidirectional relation in the same transaction.
//
// Nothing else may write a relation value: the edge table is the source of truth
// and the stored value is a cache derived from it.
type Maintainer struct {
	ids idgen.Generator
}

// NewMaintainer builds the write-time relation maintenance.
func NewMaintainer(d Deps) *Maintainer { return &Maintainer{ids: idgen.Or(d.IDs)} }

// Prepare collects the relation fields of one table. A table without relation
// fields pays nothing: the maintenance is nil and the write path skips it.
func (m *Maintainer) Prepare(_ context.Context, _ data.Table, fields []data.Field) (records.RelationMaintenance, error) {
	relations := make(map[string]relationField, 2)
	for _, field := range fields {
		target, ok := TargetTableID(field)
		if !ok {
			continue
		}
		symmetry, _ := SymmetryOf(field)
		relations[field.ID] = relationField{
			field: field, target: target, mirror: symmetry,
			multiple: field.Type == fieldtype.DuplexLink,
		}
	}
	if len(relations) == 0 {
		return nil, nil
	}
	return &maintenance{ids: m.ids, relations: relations}, nil
}

// relationField is one relation field as the maintenance needs it.
type relationField struct {
	field    data.Field
	target   string
	mirror   string
	multiple bool
}

// maintenance is the prepared maintenance of one write transaction.
type maintenance struct {
	ids       idgen.Generator
	relations map[string]relationField
}

// Apply maintains every relation field present in the write.
func (m *maintenance) Apply(ctx context.Context, q db.Querier, table data.Table, recordID string, at time.Time, values map[string]any) (map[string]any, error) {
	fieldIDs := make([]string, 0, len(values))
	for fieldID := range values {
		if _, ok := m.relations[fieldID]; ok {
			fieldIDs = append(fieldIDs, fieldID)
		}
	}
	if len(fieldIDs) == 0 {
		return nil, nil
	}
	sort.Strings(fieldIDs)
	out := make(map[string]any, len(fieldIDs))
	for _, fieldID := range fieldIDs {
		derived, err := m.applyField(ctx, q, table, recordID, m.relations[fieldID], values[fieldID], at)
		if err != nil {
			return nil, err
		}
		out[fieldID] = derived
	}
	return out, nil
}

// applyField synchronizes one relation cell: it deletes the edges that left the
// set, inserts the new ones (with their mirror), refreshes the other side of the
// affected targets and returns the value derived from the edges.
func (m *maintenance) applyField(ctx context.Context, q db.Querier, table data.Table, recordID string, field relationField, raw any, at time.Time) (any, error) {
	targets := uniqueIDs(storedIDs(raw))
	existing, err := fieldEdges(ctx, q, table.ID, recordID, field.field.ID)
	if err != nil {
		return nil, err
	}
	removed := difference(existing, targets)
	added := difference(targets, existing)
	if len(removed) > 0 {
		if err := deleteEdges(ctx, q, table.ID, recordID, field.field.ID, removed); err != nil {
			return nil, err
		}
		if field.mirror != "" {
			if err := deleteMirrorEdges(ctx, q, field, recordID, removed); err != nil {
				return nil, err
			}
		}
	}
	if len(added) > 0 {
		if err := m.insertEdges(ctx, q, table, recordID, field, added, at); err != nil {
			return nil, err
		}
	}
	for _, target := range append(append([]string{}, added...), removed...) {
		if err := refreshPeer(ctx, q, field, target, recordID, at); err != nil {
			return nil, err
		}
	}
	ids, err := fieldEdges(ctx, q, table.ID, recordID, field.field.ID)
	if err != nil {
		return nil, err
	}
	return renderValue(ids, field.multiple), nil
}

// insertEdges writes the forward edges of one cell and, for a bidirectional
// relation, the mirror edge of every target.
func (m *maintenance) insertEdges(ctx context.Context, q db.Querier, table data.Table, recordID string, field relationField, targets []string, at time.Time) error {
	size := len(targets)
	if field.mirror != "" {
		size *= 2
	}
	ids := make([]string, 0, size)
	tenants := make([]string, 0, size)
	apps := make([]string, 0, size)
	tables := make([]string, 0, size)
	records := make([]string, 0, size)
	fields := make([]string, 0, size)
	targetTables := make([]string, 0, size)
	targetRecords := make([]string, 0, size)
	stamps := make([]time.Time, 0, size)
	for _, target := range targets {
		ids = append(ids, m.ids.New())
		tenants = append(tenants, table.TenantID)
		apps = append(apps, table.AppID)
		tables = append(tables, table.ID)
		records = append(records, recordID)
		fields = append(fields, field.field.ID)
		targetTables = append(targetTables, field.target)
		targetRecords = append(targetRecords, target)
		stamps = append(stamps, at)
	}
	if field.mirror != "" {
		for _, target := range targets {
			ids = append(ids, m.ids.New())
			tenants = append(tenants, table.TenantID)
			apps = append(apps, table.AppID)
			tables = append(tables, field.target)
			records = append(records, target)
			fields = append(fields, field.mirror)
			targetTables = append(targetTables, table.ID)
			targetRecords = append(targetRecords, recordID)
			stamps = append(stamps, at)
		}
	}
	_, err := q.Exec(ctx,
		"INSERT INTO record_links (id, tenant_id, app_id, table_id, record_id, field_id, "+
			"target_table_id, target_record_id, created_at, updated_at) "+
			"SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], "+
			"$6::text[], $7::text[], $8::text[], $9::timestamptz[], $10::timestamptz[]) "+
			"ON CONFLICT DO NOTHING",
		ids, tenants, apps, tables, records, fields, targetTables, targetRecords, stamps, stamps)
	return err
}

// deleteEdges removes the given targets from one record cell.
func deleteEdges(ctx context.Context, q db.Querier, tableID, recordID, fieldID string, targets []string) error {
	_, err := q.Exec(ctx,
		"DELETE FROM record_links WHERE table_id=$1 AND record_id=$2 AND field_id=$3 AND target_record_id = ANY($4)",
		tableID, recordID, fieldID, targets)
	return err
}

// deleteMirrorEdges removes the mirror row of every removed target.
func deleteMirrorEdges(ctx context.Context, q db.Querier, field relationField, recordID string, removed []string) error {
	_, err := q.Exec(ctx,
		"DELETE FROM record_links WHERE table_id=$1 AND field_id=$2 AND record_id = ANY($3) AND target_record_id=$4",
		field.target, field.mirror, removed, recordID)
	return err
}

// refreshPeer re-derives the mirror cell of one affected target record. The
// reverse snapshot changes with the forward edge, so the peer record gets a new
// version; the update is skipped when the value is already right.
func refreshPeer(ctx context.Context, q db.Querier, field relationField, targetRecord, sourceRecord string, at time.Time) error {
	if field.mirror == "" {
		return nil
	}
	ids, err := fieldEdges(ctx, q, field.target, targetRecord, field.mirror)
	if err != nil {
		return err
	}
	var encoded *string
	if len(ids) > 0 {
		value, err := jsonArray(ids)
		if err != nil {
			return err
		}
		encoded = &value
	}
	_, err = q.Exec(ctx,
		"UPDATE records SET data = CASE WHEN $4::jsonb IS NULL THEN data - $3 "+
			"ELSE jsonb_set(data, ARRAY[$3], $4::jsonb, true) END, "+
			"version = version + 1, updated_at = $5 "+
			"WHERE table_id=$1 AND id=$2 "+
			"AND COALESCE(data -> $3, 'null'::jsonb) IS DISTINCT FROM COALESCE($4::jsonb, 'null'::jsonb)",
		field.target, targetRecord, field.mirror, encoded, at)
	return err
}

// fieldEdges lists the live targets of one record cell in a stable order.
func fieldEdges(ctx context.Context, q db.Querier, tableID, recordID, fieldID string) ([]string, error) {
	rows, err := q.Query(ctx,
		"SELECT target_record_id FROM record_links "+
			"WHERE table_id=$1 AND record_id=$2 AND field_id=$3 AND deleted_at IS NULL "+
			"ORDER BY target_record_id",
		tableID, recordID, fieldID)
	if _, err := db.One("link", []string{}, err); err != nil {
		return nil, err
	}
	defer rows.Close()
	edges, err := db.Collect(rows, func(r pgx.Rows) (string, error) {
		var id string
		err := r.Scan(&id)
		return id, err
	})
	if _, err := db.One("link", edges, err); err != nil {
		return nil, err
	}
	return edges, nil
}

// renderValue renders the derived edges as the stored value: an ordered array for
// a multi-value relation, the single target id for the M1 type, nothing for an
// empty set.
func renderValue(ids []string, multiple bool) any {
	if len(ids) == 0 {
		return nil
	}
	if multiple {
		return ids
	}
	return ids[0]
}

// uniqueIDs trims and de-duplicates a target list.
func uniqueIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// difference returns the members of left that right does not hold.
func difference(left, right []string) []string {
	if len(left) == 0 {
		return nil
	}
	known := make(map[string]struct{}, len(right))
	for _, id := range right {
		known[id] = struct{}{}
	}
	out := make([]string, 0, len(left))
	for _, id := range left {
		if _, ok := known[id]; ok {
			continue
		}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// jsonArray encodes an id list as the JSON array stored in records.data.
func jsonArray(ids []string) (string, error) {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}
