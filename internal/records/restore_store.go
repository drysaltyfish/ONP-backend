package records

import (
	"context"
	"strconv"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
)

// restoreRecordsOf reads the records one restore may change: the active rows of
// the table, narrowed to the requested ids when the caller named them and to the
// caller's stored row predicate.
//
// The predicate is ANDed into the statement by the query slice's compiler
// (RowScopeCompiler, ADR-0016), so a row the caller may not see is never read
// and the table-level restore has one row set, not an in-process second filter.
// A soft-deleted record is not restorable here (its deletion is a record event,
// not a cell history), so it is left out.
func (s *Service) restoreRecordsOf(ctx context.Context, q db.Querier, scope ReadScope, recordIDs []string) ([]Record, error) {
	args := []any{scope.Table.TenantID, scope.Table.ID}
	where := "tenant_id=$1 AND table_id=$2 AND deleted_at IS NULL"
	if recordIDs != nil {
		args = append(args, recordIDs)
		where += " AND id = ANY($" + strconv.Itoa(len(args)) + ")"
	}
	clause, err := s.rowScope.RowScopeClause(ctx, scope, len(args)+1)
	if err != nil {
		return nil, err
	}
	if clause.SQL != "" {
		where += " AND " + clause.SQL
		args = append(args, clause.Args...)
	}
	statement := "SELECT " + recordColumns + " FROM records WHERE " + where + " ORDER BY id"
	rows, err := q.Query(ctx, statement, args...)
	if _, err := db.One("record", []Record{}, err); err != nil {
		return nil, err
	}
	defer rows.Close()
	records, err := db.Collect(rows, func(row pgx.Rows) (Record, error) { return scanRecord(row) })
	if _, err := db.One("record", records, err); err != nil {
		return nil, err
	}
	return records, nil
}

// replayStates answers, for every record of one table, the value every field had
// at the target point: the after value of the last cell write at or before it.
// A field without such a write is absent, which the replay reads as "empty" only
// when the cell is answerable for another reason (ADR-0016 decision 1).
//
// The whole table is read in one statement: DISTINCT ON (record_id, field_id)
// picks the newest operation of each cell, and the sequence tie-breaks the
// operations of a single write so the answer is total.
func replayStates(ctx context.Context, q db.Querier, tableID string, point restorePoint, recordIDs []string) (map[string]map[string]any, error) {
	where := "table_id=$1 AND kind='" + OpCellWrite + "'"
	args := []any{tableID}
	if point.byTime {
		args = append(args, point.at)
		where += " AND created_at <= $" + strconv.Itoa(len(args))
	} else {
		args = append(args, point.seq)
		where += " AND seq <= $" + strconv.Itoa(len(args))
	}
	if recordIDs != nil {
		args = append(args, recordIDs)
		where += " AND record_id = ANY($" + strconv.Itoa(len(args)) + ")"
	}
	statement := "SELECT DISTINCT ON (record_id, field_id) record_id, field_id, after_value FROM operations" +
		" WHERE " + where + " ORDER BY record_id, field_id, seq DESC"
	rows, err := q.Query(ctx, statement, args...)
	if _, err := db.One("operation", map[string]map[string]any{}, err); err != nil {
		return nil, err
	}
	defer rows.Close()
	replay, err := db.Collect(rows, func(row pgx.Rows) (replayCell, error) {
		var (
			cell replayCell
			raw  []byte
		)
		if err := row.Scan(&cell.recordID, &cell.fieldID, &raw); err != nil {
			return replayCell{}, err
		}
		cell.value = decodeJSON(raw)
		return cell, nil
	})
	if _, err := db.One("operation", replay, err); err != nil {
		return nil, err
	}
	states := make(map[string]map[string]any, len(replay))
	for _, cell := range replay {
		fields, ok := states[cell.recordID]
		if !ok {
			fields = make(map[string]any, 4)
			states[cell.recordID] = fields
		}
		fields[cell.fieldID] = cell.value
	}
	return states, nil
}

// replayCell is one (record, field) target value of a replay.
type replayCell struct {
	recordID string
	fieldID  string
	value    any
}
