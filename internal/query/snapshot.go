package query

import (
	"context"
	"errors"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/jackc/pgx/v5"
)

// SnapshotPage is the read-only snapshot entry ticket 10 consumes to catch a
// subscriber up: the caller passes the table it authenticated and its own
// REPEATABLE READ transaction, and receives the table sequence observed in that
// transaction plus one page of records trimmed to the caller's field
// permissions.
//
// The page is read inside the caller's transaction, so the sequence and the rows
// describe the same snapshot; writes committed after the snapshot started are
// not visible. This function never writes: it only selects.
func (s *Service) SnapshotPage(ctx context.Context, tx pgx.Tx, table data.Table, req Request) (Snapshot, error) {
	if tx == nil {
		return Snapshot{}, errs.Internal(errors.New("query: snapshot needs a transaction"))
	}
	scope, err := s.records.ReadScope(ctx, table.ID)
	if err != nil {
		return Snapshot{}, err
	}
	if table.TenantID != "" && scope.Table.TenantID != table.TenantID {
		// A table handed in from another tenant is never readable.
		return Snapshot{}, errs.NotFound("table")
	}
	seq, err := tableSeqInTx(ctx, tx, scope.Table.TenantID, scope.Table.ID)
	if err != nil {
		return Snapshot{}, err
	}
	page, err := s.pageScope(ctx, tx, scope, req)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{
		TableID: scope.Table.ID, Seq: seq, Items: page.Items,
		Total: page.Total, NextCursor: page.NextCursor,
	}, nil
}

// Snapshot returns the table sequence of one table inside the caller's
// transaction. Ticket 10 uses it as the readable cursor watermark of a catch-up
// range.
func (s *Service) Snapshot(ctx context.Context, tx pgx.Tx, table data.Table) (int64, error) {
	scope, err := s.records.ReadScope(ctx, table.ID)
	if err != nil {
		return 0, err
	}
	if table.TenantID != "" && scope.Table.TenantID != table.TenantID {
		return 0, errs.NotFound("table")
	}
	return tableSeqInTx(ctx, tx, scope.Table.TenantID, scope.Table.ID)
}

func tableSeqInTx(ctx context.Context, tx pgx.Tx, tenantID, tableID string) (int64, error) {
	var seq int64
	scanErr := tx.QueryRow(ctx, "SELECT seq FROM tables WHERE id=$1 AND tenant_id=$2", tableID, tenantID).Scan(&seq)
	if _, err := db.One("table", seq, scanErr); err != nil {
		return 0, err
	}
	return seq, nil
}
