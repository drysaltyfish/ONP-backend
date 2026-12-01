package data

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

// UniqueValue is one row of the record_unique_values helper table. The key is
// (table, field, value hash): the normalized value is stored for readability
// while the hash keeps long text inside the index size limit.
type UniqueValue struct {
	TenantID string
	TableID  string
	FieldID  string
	RecordID string
	Value    string
}

// UniqueValueHash is the stable key of a normalized unique value.
func UniqueValueHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:16])
}

// InsertUniqueValue inserts one row and reports whether it was inserted. A
// false result means the value already exists in the field, which is the
// duplicate-value conflict ticket 07 surfaces as 409.
func InsertUniqueValue(ctx context.Context, q db.Querier, value UniqueValue) (bool, error) {
	tag, err := q.Exec(ctx, `INSERT INTO record_unique_values (tenant_id, table_id, field_id, record_id, value, value_hash)
		VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (table_id, field_id, value_hash) DO NOTHING`,
		value.TenantID, value.TableID, value.FieldID, value.RecordID, value.Value, UniqueValueHash(value.Value))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// DeleteUniqueValuesForRecord removes the unique rows of one record.
func DeleteUniqueValuesForRecord(ctx context.Context, q db.Querier, tableID, recordID string) error {
	_, err := q.Exec(ctx, "DELETE FROM record_unique_values WHERE table_id=$1 AND record_id=$2", tableID, recordID)
	return err
}

// DeleteUniqueValue removes one (record, field) unique row.
func DeleteUniqueValue(ctx context.Context, q db.Querier, tableID, fieldID, recordID string) error {
	_, err := q.Exec(ctx, "DELETE FROM record_unique_values WHERE table_id=$1 AND field_id=$2 AND record_id=$3",
		tableID, fieldID, recordID)
	return err
}

// DeleteUniqueValuesForField removes the unique rows of one field.
func DeleteUniqueValuesForField(ctx context.Context, q db.Querier, tableID, fieldID string) error {
	_, err := q.Exec(ctx, "DELETE FROM record_unique_values WHERE table_id=$1 AND field_id=$2", tableID, fieldID)
	return err
}

// recordValue is the raw JSON value of one field in one record.
type recordValue struct {
	RecordID string
	Raw      string
}

// countFieldValues counts the records that carry a value for one field, deleted
// records included: a conversion also rewrites values that can still be
// restored (ticket 14 bounds the work of one request with this count).
func countFieldValues(ctx context.Context, q db.Querier, tableID, fieldID string) (int64, error) {
	var total int64
	err := q.QueryRow(ctx, "SELECT count(*) FROM records WHERE table_id=$1 AND data ? $2", tableID, fieldID).Scan(&total)
	return total, err
}

// recordValuesBatch reads one keyset page of stored field values ordered by
// record id. The caller passes the last id of the previous page as afterID and
// rewrites the page before asking for the next one, so a field of any size is
// converted with a heap bounded by the page, not the table (ticket 14).
func recordValuesBatch(ctx context.Context, q db.Querier, tableID, fieldID, afterID string, limit int) ([]recordValue, error) {
	rows, err := q.Query(ctx, `SELECT id, (data->$2)::text FROM records
		WHERE table_id=$1 AND data ? $2 AND id > $3
		ORDER BY id LIMIT $4`, tableID, fieldID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return db.Collect(rows, func(r pgx.Rows) (recordValue, error) {
		var value recordValue
		err := r.Scan(&value.RecordID, &value.Raw)
		return value, err
	})
}

// rewriteRecordValuesBatch writes one converted page back in one statement. The
// page is bounded by limit.convert_batch, so the parameter arrays and the
// statement stay small (ticket 14).
func rewriteRecordValuesBatch(ctx context.Context, q db.Querier, fieldID string, ids, values []string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := q.Exec(ctx, `UPDATE records AS r SET data = jsonb_set(r.data, ARRAY[$1], v.value::jsonb)
		FROM (SELECT unnest($2::text[]) AS id, unnest($3::text[]) AS value) AS v
		WHERE r.id = v.id`, fieldID, ids, values)
	return err
}

// removeFieldValues drops the key from every record of the table.
func removeFieldValues(ctx context.Context, q db.Querier, tableID, fieldID string) error {
	_, err := q.Exec(ctx, "UPDATE records SET data = data - $2 WHERE table_id=$1 AND data ? $2", tableID, fieldID)
	return err
}

// archiveFieldValues copies every stored value of the field into the archive
// row of the deleted field. It runs before the key is removed from records.
func archiveFieldValues(ctx context.Context, q db.Querier, archiveID, tableID, fieldID string) error {
	_, err := q.Exec(ctx, `INSERT INTO deleted_field_values (deleted_field_id, tenant_id, table_id, record_id, value)
		SELECT $1, tenant_id, table_id, id, data->$3 FROM records WHERE table_id=$2 AND data ? $3
		ON CONFLICT (deleted_field_id, record_id) DO NOTHING`, archiveID, tableID, fieldID)
	return err
}

// restoreFieldValues puts the archived values back into the active records.
func restoreFieldValues(ctx context.Context, q db.Querier, archiveID, fieldID string) error {
	_, err := q.Exec(ctx, `UPDATE records AS r SET data = jsonb_set(r.data, ARRAY[$1], v.value)
		FROM deleted_field_values AS v
		WHERE v.deleted_field_id=$2 AND v.record_id = r.id AND r.deleted_at IS NULL`, fieldID, archiveID)
	return err
}

// recordsMissingField counts the active records without a value for the field.
func recordsMissingField(ctx context.Context, q db.Querier, tableID, fieldID string) (int64, error) {
	var total int64
	err := q.QueryRow(ctx, "SELECT count(*) FROM records "+
		"WHERE table_id=$1 AND deleted_at IS NULL AND data->>$2 IS NULL", tableID, fieldID).Scan(&total)
	return total, err
}
