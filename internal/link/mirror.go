package link

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/jackc/pgx/v5"
)

// MirrorHooks keeps the two sides of a bidirectional relation consistent while
// the data slice changes the schema: creating a duplex field creates its mirror
// on the target table, deleting either side deletes both, and the stored edges
// follow the definition. Every method runs inside the schema transaction, so a
// failure rolls the definition change back.
type MirrorHooks struct{}

// NewMirrorHooks builds the schema hooks of the relation slice.
func NewMirrorHooks() *MirrorHooks { return &MirrorHooks{} }

// FieldCreated creates the mirror field of a fresh bidirectional relation. The
// mirror points back at the source table and names the source field through
// symmetry_of; the data slice records the mirror id in the source definition.
func (h *MirrorHooks) FieldCreated(ctx context.Context, tx pgx.Tx, table data.Table, field data.Field) (*data.PeerField, error) {
	if field.Type != fieldtype.DuplexLink {
		return nil, nil
	}
	target, ok := TargetTableID(field)
	if !ok {
		return nil, nil
	}
	name, err := mirrorFieldName(ctx, tx, target, table.Name)
	if err != nil {
		return nil, err
	}
	return &data.PeerField{
		TableID: target,
		Input: data.FieldInput{
			Name: name,
			Type: fieldtype.DuplexLink,
			Property: map[string]any{
				PropertyTargetTableID: table.ID,
				propertySymmetryOf:    field.ID,
			},
		},
		SourcePropertyKey: propertySymmetryOf,
	}, nil
}

// FieldDeleting drops the edges of a relation field and names its mirror for
// deletion. The mirror is only deleted when it still points back at this field,
// so a half-broken definition cannot cascade into an unrelated field.
func (h *MirrorHooks) FieldDeleting(ctx context.Context, tx pgx.Tx, table data.Table, field data.Field) (*data.PeerFieldRef, error) {
	if err := deleteFieldEdges(ctx, tx, table.ID, field.ID); err != nil {
		return nil, err
	}
	if !IsRelation(field) {
		return nil, nil
	}
	symmetry, ok := SymmetryOf(field)
	if !ok {
		return nil, nil
	}
	target, ok := TargetTableID(field)
	if !ok {
		return nil, nil
	}
	peer, err := loadRelationField(ctx, tx, table.TenantID, target, symmetry)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if back, ok := SymmetryOf(peer); !ok || back != field.ID {
		return nil, nil
	}
	if err := deleteFieldEdges(ctx, tx, target, symmetry); err != nil {
		return nil, err
	}
	return &data.PeerFieldRef{TableID: target, FieldID: symmetry}, nil
}

// FieldRestored rebuilds the edges of a restored relation field from its
// restored values. A bidirectional relation cannot be restored: its mirror field
// was deleted with it and would come back without a counterpart.
func (h *MirrorHooks) FieldRestored(ctx context.Context, tx pgx.Tx, table data.Table, field data.Field) error {
	switch field.Type {
	case fieldtype.DuplexLink:
		return errs.Fields("a bidirectional relation cannot be restored", []map[string]any{
			errs.FieldError("field", "create the relation again instead of restoring it"),
		})
	case fieldtype.Link:
		return backfillField(ctx, tx, table.ID, field.ID)
	default:
		return nil
	}
}

// PurgeRelations drops the edges the retention task made unreachable: those
// pointing at a table that is being physically removed, and those of a field
// whose definition no longer exists.
//
// Both statements are bounded to this run. The orphan sweep only visits the
// tenants whose table expired: an anti-join over the whole edge table would
// probe every tenant on every retention run, and an orphan edge can only be
// left behind in a tenant that is being purged at all. When no table expired
// there is no tenant to bound the sweep to, so the orphans of that run wait for
// the next run that purges a table of their tenant.
func (h *MirrorHooks) PurgeRelations(ctx context.Context, tx pgx.Tx, tableIDs []string) error {
	if len(tableIDs) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, "DELETE FROM record_links WHERE target_table_id = ANY($1)", tableIDs); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "DELETE FROM record_links WHERE tenant_id IN "+
		"(SELECT tenant_id FROM tables WHERE id = ANY($1)) AND NOT EXISTS "+
		"(SELECT 1 FROM fields f WHERE f.id = record_links.field_id)", tableIDs)
	return err
}

// mirrorFieldName picks the name of a mirror field: the name of the source
// table, with a numeric suffix when the peer table already uses it. Field names
// are unique per table and case-insensitive, so the check is too.
func mirrorFieldName(ctx context.Context, q db.Querier, tableID, base string) (string, error) {
	rows, err := q.Query(ctx, "SELECT lower(name) FROM fields WHERE table_id=$1 AND deleted_at IS NULL", tableID)
	if _, err := db.One("field", []string{}, err); err != nil {
		return "", err
	}
	defer rows.Close()
	taken, err := db.Collect(rows, func(r pgx.Rows) (string, error) {
		var name string
		err := r.Scan(&name)
		return name, err
	})
	if _, err := db.One("field", taken, err); err != nil {
		return "", err
	}
	known := make(map[string]struct{}, len(taken))
	for _, name := range taken {
		known[name] = struct{}{}
	}
	base = truncateName(base, data.MaxNameLength)
	candidate := base
	for suffix := 2; ; suffix++ {
		if _, exists := known[strings.ToLower(candidate)]; !exists {
			return candidate, nil
		}
		label := " " + strconv.Itoa(suffix)
		candidate = truncateName(base, data.MaxNameLength-len(label)) + label
	}
}

// truncateName shortens a name to at most limit characters without splitting a
// rune.
func truncateName(name string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(strings.TrimSpace(name))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit])
}

// loadRelationField loads the type and property of one relation field.
func loadRelationField(ctx context.Context, q db.Querier, tenantID, tableID, fieldID string) (data.Field, error) {
	var field data.Field
	var encoded []byte
	err := q.QueryRow(ctx, "SELECT type, property FROM fields "+
		"WHERE id=$1 AND table_id=$2 AND tenant_id=$3 AND deleted_at IS NULL",
		fieldID, tableID, tenantID).Scan(&field.Type, &encoded)
	if err != nil {
		return data.Field{}, err
	}
	if err := json.Unmarshal(encoded, &field.Property); err != nil {
		return data.Field{}, errs.Internal(err)
	}
	field.ID, field.TableID, field.TenantID = fieldID, tableID, tenantID
	return field, nil
}

// deleteFieldEdges removes every live edge of one relation field.
func deleteFieldEdges(ctx context.Context, q db.Querier, tableID, fieldID string) error {
	_, err := q.Exec(ctx, "DELETE FROM record_links WHERE table_id=$1 AND field_id=$2", tableID, fieldID)
	return err
}

// backfillField rebuilds the edges of one field from its stored values.
func backfillField(ctx context.Context, q db.Querier, tableID, fieldID string) error {
	_, err := q.Exec(ctx, "SELECT link_backfill_record_links($1, $2)", tableID, fieldID)
	return err
}
