package collab

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// store is the read-only SQL surface of the collaboration channel. It never
// writes: the operations log belongs to the record write path, and presence
// and cursor are never persisted.
type store struct{ pool *pgxpool.Pool }

// storedOp is one row of the operations log as the channel reads it.
type storedOp struct {
	Seq           int64
	RecordID      string
	FieldID       string
	ActorID       string
	BaseVersion   int64
	ResultVersion int64
	Kind          string
	Before        any
	After         any
	ClientOpID    string
	At            time.Time
}

// tenantStatus reads the current status of one tenant.
func (st *store) tenantStatus(ctx context.Context, tenantID string) (string, error) {
	if st.pool == nil || tenantID == "" {
		return "", nil
	}
	var status string
	scanErr := st.pool.QueryRow(ctx, "SELECT status FROM tenants WHERE id=$1", tenantID).Scan(&status)
	if errors.Is(scanErr, pgx.ErrNoRows) {
		return "missing", nil
	}
	if _, err := db.One("tenant", status, scanErr); err != nil {
		return "", err
	}
	return status, nil
}

// lookupClientOp finds the operation a repeated client operation id already
// produced. It is the read half of idempotency: the write half lives inside
// ApplyCell, which allocates neither a version nor a sequence on a replay.
func (st *store) lookupClientOp(ctx context.Context, tableID, actorID, opID string) (storedOp, bool, error) {
	if st.pool == nil || opID == "" {
		return storedOp{}, false, nil
	}
	row := st.pool.QueryRow(ctx,
		"SELECT seq, record_id, COALESCE(field_id,''), actor_id, base_version, result_version, kind, "+
			"before_value, after_value, COALESCE(client_op_id,''), created_at "+
			"FROM operations WHERE table_id=$1 AND actor_id=$2 AND client_op_id=$3",
		tableID, actorID, opID)
	op, err := scanStoredOp(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return storedOp{}, false, nil
	}
	if _, err := db.One("operation", op, err); err != nil {
		return storedOp{}, false, err
	}
	return op, true, nil
}

// opsSince reads the operations after sinceSeq in sequence order.
func (st *store) opsSince(ctx context.Context, tableID string, sinceSeq int64, limit int) ([]storedOp, error) {
	if st.pool == nil || limit < 1 {
		return nil, nil
	}
	rows, err := st.pool.Query(ctx,
		"SELECT seq, record_id, COALESCE(field_id,''), actor_id, base_version, result_version, kind, "+
			"before_value, after_value, COALESCE(client_op_id,''), created_at "+
			"FROM operations WHERE table_id=$1 AND seq>$2 ORDER BY seq LIMIT $3",
		tableID, sinceSeq, limit)
	if _, err := db.One("operation", storedOp{}, err); err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, func(row pgx.Rows) (storedOp, error) {
		return scanStoredOp(row)
	})
	if _, err := db.One("operation", out, err); err != nil {
		return nil, err
	}
	if out == nil {
		out = make([]storedOp, 0)
	}
	return out, nil
}

// firstRetainedSeq is the smallest sequence the operation log still holds. It
// is the cleanup boundary: everything below it was removed by the retention
// purge and cannot be replayed. Zero means the table has no operation at all.
func (st *store) firstRetainedSeq(ctx context.Context, tableID string) (int64, error) {
	if st.pool == nil {
		return 0, nil
	}
	var oldest *int64
	scanErr := st.pool.QueryRow(ctx,
		"SELECT min(seq) FROM operations WHERE table_id=$1",
		tableID).Scan(&oldest)
	if _, err := db.One("operation", oldest, scanErr); err != nil {
		return 0, err
	}
	if oldest == nil {
		return 0, nil
	}
	return *oldest, nil
}

// rowScanner is satisfied by pgx.Row and pgx.Rows.
type rowScanner interface{ Scan(dest ...any) error }

func scanStoredOp(row rowScanner) (storedOp, error) {
	var (
		op            storedOp
		before, after []byte
	)
	if err := row.Scan(&op.Seq, &op.RecordID, &op.FieldID, &op.ActorID, &op.BaseVersion,
		&op.ResultVersion, &op.Kind, &before, &after, &op.ClientOpID, &op.At); err != nil {
		return storedOp{}, err
	}
	if len(before) > 0 {
		_ = json.Unmarshal(before, &op.Before)
	}
	if len(after) > 0 {
		_ = json.Unmarshal(after, &op.After)
	}
	return op, nil
}
