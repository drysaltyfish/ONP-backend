package data

import (
	"context"
	"encoding/json"
	"time"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

const fieldSelectColumns = "id, tenant_id, table_id, name, type, description, \"position\", is_primary, " +
	"required, unique_flag, options::text, property::text, system, created_at, updated_at"

const fieldInsertColumns = "id, tenant_id, table_id, name, type, description, \"position\", is_primary, " +
	"required, unique_flag, options, property, system, created_at, updated_at"

func scanField(row rowScanner) (Field, error) {
	var (
		field             Field
		options, property string
	)
	if err := row.Scan(&field.ID, &field.TenantID, &field.TableID, &field.Name, &field.Type,
		&field.Description, &field.Position, &field.IsPrimary, &field.Required, &field.Unique,
		&options, &property, &field.System, &field.CreatedAt, &field.UpdatedAt); err != nil {
		return Field{}, err
	}
	if err := json.Unmarshal([]byte(options), &field.Options); err != nil {
		return Field{}, err
	}
	if field.Options == nil {
		field.Options = []fieldtype.Option{}
	}
	if err := json.Unmarshal([]byte(property), &field.Property); err != nil {
		return Field{}, err
	}
	if field.Property == nil {
		field.Property = map[string]any{}
	}
	return field, nil
}

func insertField(ctx context.Context, q db.Querier, field Field) error {
	options, err := json.Marshal(field.Options)
	if err != nil {
		return err
	}
	property, err := json.Marshal(field.Property)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, "INSERT INTO fields ("+fieldInsertColumns+") VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)",
		field.ID, field.TenantID, field.TableID, field.Name, field.Type, nullText(field.Description),
		field.Position, field.IsPrimary, field.Required, field.Unique,
		string(options), string(property), field.System, field.CreatedAt, field.UpdatedAt)
	return err
}

func updateFieldRow(ctx context.Context, q db.Querier, field Field) error {
	options, err := json.Marshal(field.Options)
	if err != nil {
		return err
	}
	property, err := json.Marshal(field.Property)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, "UPDATE fields SET name=$1, type=$2, description=$3, required=$4, unique_flag=$5, "+
		"options=$6, property=$7, updated_at=$8 WHERE id=$9 AND table_id=$10",
		field.Name, field.Type, nullText(field.Description), field.Required, field.Unique,
		string(options), string(property), field.UpdatedAt, field.ID, field.TableID)
	return err
}

func fieldByID(ctx context.Context, q db.Querier, tenantID, tableID, fieldID string) (Field, error) {
	return scanField(q.QueryRow(ctx, "SELECT "+fieldSelectColumns+" FROM fields "+
		"WHERE id=$1 AND table_id=$2 AND tenant_id=$3 AND deleted_at IS NULL", fieldID, tableID, tenantID))
}

func fieldsByTable(ctx context.Context, q db.Querier, tableID string) ([]Field, error) {
	rows, err := q.Query(ctx, "SELECT "+fieldSelectColumns+" FROM fields "+
		"WHERE table_id=$1 AND deleted_at IS NULL ORDER BY \"position\", id", tableID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, func(r pgx.Rows) (Field, error) {
		return scanField(r)
	})
	if err != nil {
		return nil, err
	}

	return out, nil
}

func maxFieldPosition(ctx context.Context, q db.Querier, tableID string) (int, error) {
	var position int
	err := q.QueryRow(ctx, "SELECT COALESCE(max(\"position\"), -1) FROM fields WHERE table_id=$1 AND deleted_at IS NULL", tableID).Scan(&position)
	return position, err
}

// countUserFields counts the active client-writable fields, the unit of the
// limit.field_count key.
func countUserFields(ctx context.Context, q db.Querier, tableID string) (int64, error) {
	var total int64
	err := q.QueryRow(ctx, "SELECT count(*) FROM fields WHERE table_id=$1 AND deleted_at IS NULL AND NOT system", tableID).Scan(&total)
	return total, err
}

func deleteFieldRow(ctx context.Context, q db.Querier, tenantID, tableID, fieldID string) error {
	_, err := q.Exec(ctx, "DELETE FROM fields WHERE id=$1 AND table_id=$2 AND tenant_id=$3", fieldID, tableID, tenantID)
	return err
}

func updateFieldPositions(ctx context.Context, q db.Querier, tableID string, ids []string) error {
	_, err := q.Exec(ctx, `UPDATE fields SET "position"=ordered.ord - 1, updated_at=now()
		FROM (SELECT id, row_number() OVER () AS ord FROM unnest($2::text[]) AS id) AS ordered
		WHERE fields.id = ordered.id AND fields.table_id=$1`, tableID, ids)
	return err
}

// fieldExists reports whether the field belongs to the table and is active.
func fieldExists(ctx context.Context, q db.Querier, tenantID, tableID, fieldID string) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM fields WHERE id=$1 AND table_id=$2 AND tenant_id=$3 AND deleted_at IS NULL)",
		fieldID, tableID, tenantID).Scan(&exists)
	return exists, err
}

// --- deleted field archive ---

const deletedFieldColumns = "id, tenant_id, table_id, field_id, name, type, description, \"position\", " +
	"is_primary, required, unique_flag, options::text, property::text, system, created_at, updated_at, deleted_at, purge_after"

func insertDeletedField(ctx context.Context, q db.Querier, field Field, archiveID string, deletedAt, purgeAfter time.Time) error {
	options, err := json.Marshal(field.Options)
	if err != nil {
		return err
	}
	property, err := json.Marshal(field.Property)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, `INSERT INTO deleted_fields
		(id, tenant_id, table_id, field_id, name, type, description, "position", is_primary, required,
		 unique_flag, options, property, system, created_at, updated_at, deleted_at, purge_after)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
		archiveID, field.TenantID, field.TableID, field.ID, field.Name, field.Type, nullText(field.Description),
		field.Position, field.IsPrimary, field.Required, field.Unique, string(options), string(property),
		field.System, field.CreatedAt, field.UpdatedAt, deletedAt, purgeAfter)
	return err
}

func archivedFieldByFieldID(ctx context.Context, q db.Querier, tenantID, tableID, fieldID string) (Field, string, time.Time, error) {
	var (
		field      Field
		archiveID  string
		options    string
		property   string
		deletedAt  time.Time
		purgeAfter time.Time
	)
	err := q.QueryRow(ctx, "SELECT "+deletedFieldColumns+" FROM deleted_fields "+
		"WHERE field_id=$1 AND table_id=$2 AND tenant_id=$3 ORDER BY deleted_at DESC LIMIT 1",
		fieldID, tableID, tenantID).Scan(&archiveID, &field.TenantID, &field.TableID, &field.ID, &field.Name,
		&field.Type, &field.Description, &field.Position, &field.IsPrimary, &field.Required, &field.Unique,
		&options, &property, &field.System, &field.CreatedAt, &field.UpdatedAt, &deletedAt, &purgeAfter)
	if err != nil {
		return Field{}, "", time.Time{}, err
	}
	if err := json.Unmarshal([]byte(options), &field.Options); err != nil {
		return Field{}, "", time.Time{}, err
	}
	if err := json.Unmarshal([]byte(property), &field.Property); err != nil {
		return Field{}, "", time.Time{}, err
	}
	return field, archiveID, purgeAfter, nil
}

func deleteArchivedField(ctx context.Context, q db.Querier, archiveID string) error {
	_, err := q.Exec(ctx, "DELETE FROM deleted_fields WHERE id=$1", archiveID)
	return err
}

func deleteExpiredFieldArchives(ctx context.Context, q db.Querier, cutoff time.Time) (int64, error) {
	tag, err := q.Exec(ctx, "DELETE FROM deleted_fields WHERE deleted_at < $1", cutoff)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func deleteFieldArchiveForField(ctx context.Context, q db.Querier, tableID, fieldID string) error {
	_, err := q.Exec(ctx, "DELETE FROM deleted_fields WHERE table_id=$1 AND field_id=$2", tableID, fieldID)
	return err
}
