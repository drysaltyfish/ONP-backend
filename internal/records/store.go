package records

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/jackc/pgx/v5"
)

const recordColumns = "id, tenant_id, table_id, data, version, created_at, created_by, updated_at, updated_by, deleted_at"

type rowScanner interface {
	Scan(dest ...any) error
}

// isNoRows reports a missing row.
func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// scanRecord decodes one records row.
func scanRecord(row rowScanner) (Record, error) {
	var (
		record   Record
		raw      []byte
		created  time.Time
		updated  time.Time
		deleted  *time.Time
		createBy *string
		updateBy *string
	)
	if err := row.Scan(&record.ID, &record.TenantID, &record.TableID, &raw, &record.Version,
		&created, &createBy, &updated, &updateBy, &deleted); err != nil {
		return Record{}, err
	}
	record.CreatedAt = created
	record.UpdatedAt = updated
	record.DeletedAt = deleted
	record.CreatedBy = createBy
	record.UpdatedBy = updateBy
	record.Data = map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &record.Data); err != nil {
			return Record{}, err
		}
	}
	return record, nil
}

// recordByID loads one record of a table. includeDeleted selects the restore
// path; the default read path never sees a soft-deleted row.
func recordByID(ctx context.Context, q data.Querier, tenantID, tableID, recordID string, includeDeleted bool) (Record, error) {
	query := "SELECT " + recordColumns + " FROM records WHERE id=$1 AND table_id=$2 AND tenant_id=$3"
	if !includeDeleted {
		query += " AND deleted_at IS NULL"
	}
	return scanRecord(q.QueryRow(ctx, query, recordID, tableID, tenantID))
}

// recordForUpdate locks one record row for the rest of the transaction.
func recordForUpdate(ctx context.Context, q data.Querier, tenantID, tableID, recordID string, includeDeleted bool) (Record, error) {
	query := "SELECT " + recordColumns + " FROM records WHERE id=$1 AND table_id=$2 AND tenant_id=$3"
	if !includeDeleted {
		query += " AND deleted_at IS NULL"
	}
	query += " FOR UPDATE"
	return scanRecord(q.QueryRow(ctx, query, recordID, tableID, tenantID))
}

// tableForRead loads an active table whose application is active, without
// taking the write lock. The dry-run and read paths use it.
func tableForRead(ctx context.Context, q data.Querier, tenantID, tableID string) (data.Table, error) {
	var table data.Table
	err := q.QueryRow(ctx, `SELECT t.id, t.tenant_id, t.app_id, t.name, t.seq, t.auto_number_seq,
		t.record_count, t.field_count, t.created_at, t.updated_at, t.deleted_at
		FROM tables t JOIN apps a ON a.id = t.app_id
		WHERE t.id=$1 AND t.tenant_id=$2 AND t.deleted_at IS NULL AND a.deleted_at IS NULL`, tableID, tenantID).
		Scan(&table.ID, &table.TenantID, &table.AppID, &table.Name, &table.Seq, &table.AutoNumberSeq,
			&table.RecordCount, &table.FieldCount, &table.CreatedAt, &table.UpdatedAt, &table.DeletedAt)
	return table, err
}

// insertRecord stores a new record row.
func insertRecord(ctx context.Context, q data.Querier, record Record) error {
	_, err := q.Exec(ctx, "INSERT INTO records ("+recordColumns+") VALUES ($1,$2,$3,$4::jsonb,$5,$6,$7,$8,$9,$10)",
		record.ID, record.TenantID, record.TableID, jsonArg(record.Data), record.Version,
		record.CreatedAt, record.CreatedBy, record.UpdatedAt, record.UpdatedBy, record.DeletedAt)
	return err
}

// updateRecordRow writes the changed data, the bumped version and the updater.
func updateRecordRow(ctx context.Context, q data.Querier, record Record) error {
	_, err := q.Exec(ctx, `UPDATE records SET data=$1::jsonb, version=$2, updated_at=$3, updated_by=$4
		WHERE id=$5 AND table_id=$6 AND tenant_id=$7`,
		jsonArg(record.Data), record.Version, record.UpdatedAt, record.UpdatedBy,
		record.ID, record.TableID, record.TenantID)
	return err
}

// softDeleteRecordRow marks one record deleted.
func softDeleteRecordRow(ctx context.Context, q data.Querier, record Record, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE records SET deleted_at=$1, version=$2, updated_at=$1, updated_by=$3
		WHERE id=$4 AND table_id=$5 AND deleted_at IS NULL`,
		at, record.Version, record.UpdatedBy, record.ID, record.TableID)
	return err
}

// restoreRecordRow clears the deletion mark and bumps the version.
func restoreRecordRow(ctx context.Context, q data.Querier, record Record, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE records SET deleted_at=NULL, version=$1, updated_at=$2, updated_by=$3
		WHERE id=$4 AND table_id=$5`,
		record.Version, at, record.UpdatedBy, record.ID, record.TableID)
	return err
}

// adjustTableCounters allocates the table sequence block and applies the
// active-record delta in one statement. The caller holds the table row lock,
// so no second writer can interleave. Auto numbers are allocated separately,
// before the record rows are inserted, because their value is part of the row.
func adjustTableCounters(ctx context.Context, q data.Querier, tableID string, ops, records int64) (seq, recordCount int64, err error) {
	err = q.QueryRow(ctx, `UPDATE tables
		SET seq = seq + $1, record_count = record_count + $2
		WHERE id=$3
		RETURNING seq, record_count`, ops, records, tableID).
		Scan(&seq, &recordCount)
	return seq, recordCount, err
}

// allocateAutoNumbers reserves n consecutive auto numbers and returns the
// first one. The caller holds the table row lock.
func allocateAutoNumbers(ctx context.Context, q data.Querier, tableID string, n int64) (int64, error) {
	if n <= 0 {
		return 0, nil
	}
	var end int64
	if err := q.QueryRow(ctx, "UPDATE tables SET auto_number_seq = auto_number_seq + $1 WHERE id=$2 RETURNING auto_number_seq",
		n, tableID).Scan(&end); err != nil {
		return 0, err
	}
	return end - n + 1, nil
}

// insertOperations appends the operations of one committed write.
func insertOperations(ctx context.Context, q data.Querier, ops []Operation) error {
	const columns = 15
	const chunk = 200
	for start := 0; start < len(ops); start += chunk {
		end := start + chunk
		if end > len(ops) {
			end = len(ops)
		}
		part := ops[start:end]
		var builder strings.Builder
		builder.WriteString("INSERT INTO operations (tenant_id, table_id, seq, record_id, field_id, actor_id, " +
			"base_version, result_version, kind, before_value, after_value, request_id, client_op_id, " +
			"broadcast_status, created_at) VALUES ")
		args := make([]any, 0, len(part)*columns)
		for i, op := range part {
			if i > 0 {
				builder.WriteString(",")
			}
			base := len(args)
			builder.WriteString("(")
			for column := 0; column < columns; column++ {
				if column > 0 {
					builder.WriteString(",")
				}
				switch column {
				case 9, 10:
					builder.WriteString("$")
					builder.WriteString(itoa(base + column + 1))
					builder.WriteString("::jsonb")
				default:
					builder.WriteString("$")
					builder.WriteString(itoa(base + column + 1))
				}
			}
			builder.WriteString(")")
			before, err := optionalJSON(op.Kind, op.Before)
			if err != nil {
				return err
			}
			after, err := optionalJSON(op.Kind, op.After)
			if err != nil {
				return err
			}
			fieldID := any(nil)
			if op.FieldID != "" {
				fieldID = op.FieldID
			}
			clientOpID := any(nil)
			if op.ClientOpID != "" {
				clientOpID = op.ClientOpID
			}
			args = append(args, op.TenantID, op.TableID, op.Seq, op.RecordID, fieldID, op.ActorID,
				op.BaseVersion, op.ResultVersion, op.Kind, before, after, op.RequestID, clientOpID,
				op.Broadcast, op.At)
		}
		if _, err := q.Exec(ctx, builder.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

// optionalJSON renders a value for a jsonb column. Cell writes always store a
// JSON document (including null) so a cleared value is distinguishable from a
// record-level event, which stores SQL NULL.
func optionalJSON(kind string, value any) (any, error) {
	if kind != OpCellWrite {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}

// markBroadcast moves the operations of one write to their final broadcast
// state. It runs after the commit, in its own statement.
func markBroadcast(ctx context.Context, q data.Querier, tableID string, seqs []int64, status string) error {
	if len(seqs) == 0 {
		return nil
	}
	_, err := q.Exec(ctx, "UPDATE operations SET broadcast_status=$1 WHERE table_id=$2 AND seq = ANY($3)",
		status, tableID, seqs)
	return err
}

// uniqueRecordID returns the record that already owns a normalized value.
func uniqueRecordID(ctx context.Context, q data.Querier, tableID, fieldID, hash string) (string, error) {
	var recordID string
	err := q.QueryRow(ctx, "SELECT record_id FROM record_unique_values WHERE table_id=$1 AND field_id=$2 AND value_hash=$3",
		tableID, fieldID, hash).Scan(&recordID)
	if err != nil {
		if err == pgx.ErrNoRows {
			return "", nil
		}
		return "", err
	}
	return recordID, nil
}

// missingTenantUsers returns the user IDs that do not belong to the tenant.
func missingTenantUsers(ctx context.Context, q data.Querier, tenantID string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, "SELECT id FROM users WHERE tenant_id=$1 AND id = ANY($2)", tenantID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := make(map[string]struct{}, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		found[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var missing []string
	for _, id := range ids {
		if _, ok := found[id]; !ok {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// latestFieldOperation returns the newest cell write of one field at or before
// the requested version.
func latestFieldOperation(ctx context.Context, q data.Querier, tableID, recordID, fieldID string, version int64) (Operation, bool, error) {
	var (
		op         Operation
		before     []byte
		after      []byte
		clientOpID *string
	)
	err := q.QueryRow(ctx, `SELECT tenant_id, table_id, seq, record_id, field_id, actor_id, base_version,
		result_version, kind, before_value, after_value, request_id, client_op_id, broadcast_status, created_at
		FROM operations
		WHERE table_id=$1 AND record_id=$2 AND field_id=$3 AND kind='cell_write' AND result_version <= $4
		ORDER BY result_version DESC, seq DESC LIMIT 1`,
		tableID, recordID, fieldID, version).
		Scan(&op.TenantID, &op.TableID, &op.Seq, &op.RecordID, &op.FieldID, &op.ActorID,
			&op.BaseVersion, &op.ResultVersion, &op.Kind, &before, &after, &op.RequestID,
			&clientOpID, &op.Broadcast, &op.At)
	if err != nil {
		if err == pgx.ErrNoRows {
			return Operation{}, false, nil
		}
		return Operation{}, false, err
	}
	if clientOpID != nil {
		op.ClientOpID = *clientOpID
	}
	op.Before = decodeJSON(before)
	op.After = decodeJSON(after)
	return op, true, nil
}

// operationByClientOp finds a previously applied collaboration operation.
func operationByClientOp(ctx context.Context, q data.Querier, tableID, actorID, clientOpID string) (Operation, bool, error) {
	var (
		op         Operation
		before     []byte
		after      []byte
		storedOpID *string
	)
	err := q.QueryRow(ctx, `SELECT tenant_id, table_id, seq, record_id, field_id, actor_id, base_version,
		result_version, kind, before_value, after_value, request_id, client_op_id, broadcast_status, created_at
		FROM operations WHERE table_id=$1 AND actor_id=$2 AND client_op_id=$3`,
		tableID, actorID, clientOpID).
		Scan(&op.TenantID, &op.TableID, &op.Seq, &op.RecordID, &op.FieldID, &op.ActorID,
			&op.BaseVersion, &op.ResultVersion, &op.Kind, &before, &after, &op.RequestID,
			&storedOpID, &op.Broadcast, &op.At)
	if err != nil {
		if err == pgx.ErrNoRows {
			return Operation{}, false, nil
		}
		return Operation{}, false, err
	}
	if storedOpID != nil {
		op.ClientOpID = *storedOpID
	}
	op.Before = decodeJSON(before)
	op.After = decodeJSON(after)
	return op, true, nil
}

func decodeJSON(raw []byte) any {
	if len(raw) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return value
}

// jsonArg renders a value as a jsonb argument.
func jsonArg(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// itoa is a tiny helper so the insert builder does not pull in strconv at the
// call site.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	pos := len(digits)
	for n > 0 {
		pos--
		digits[pos] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[pos:])
}
