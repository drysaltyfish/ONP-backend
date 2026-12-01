package query

import (
	"context"
	"errors"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5"
)

// PrepareSnapshot resolves the read scope a snapshot read needs: the table the
// caller authenticated, its fields and the caller's effective authorization.
//
// It must be called OUTSIDE the caller's transaction. Resolving the scope reads
// the table, its fields and the caller's grants, and each of those reads takes
// its own pool connection; doing it while the caller already holds one would
// take a second connection per in-flight snapshot, so a pool with as many
// concurrent catch-ups as connections would stall (ticket 24).
//
// The resolved scope is also the tenant boundary: a table handed in from another
// tenant is a 404 here, before any transaction opens.
func (s *Service) PrepareSnapshot(ctx context.Context, table data.Table) (records.ReadScope, error) {
	scope, err := s.records.ReadScope(ctx, table.ID)
	if err != nil {
		return records.ReadScope{}, err
	}
	if table.TenantID != "" && scope.Table.TenantID != table.TenantID {
		// A table handed in from another tenant is never readable.
		return records.ReadScope{}, errs.NotFound("table")
	}
	return scope, nil
}

// SnapshotPage is the read-only snapshot entry the collaboration channel uses to
// catch a subscriber up: the caller passes a scope prepared outside its
// REPEATABLE READ transaction plus that transaction, and receives the table
// sequence observed in that transaction and one page of records trimmed to the
// caller's field permissions.
//
// The page is read inside the caller's transaction, so the sequence and the rows
// describe the same snapshot; writes committed after the snapshot started are
// not visible. This function never writes and never acquires a second pool
// connection: everything it reads goes through tx.
func (s *Service) SnapshotPage(ctx context.Context, tx pgx.Tx, scope records.ReadScope, req Request) (Snapshot, error) {
	if tx == nil {
		return Snapshot{}, errs.Internal(errors.New("query: snapshot needs a transaction"))
	}
	if scope.Table.ID == "" {
		return Snapshot{}, errs.Internal(errors.New("query: snapshot needs a prepared scope"))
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
// transaction, using a scope prepared outside it. It is the readable cursor
// watermark of a catch-up range.
func (s *Service) Snapshot(ctx context.Context, tx pgx.Tx, scope records.ReadScope) (int64, error) {
	if scope.Table.ID == "" {
		return 0, errs.Internal(errors.New("query: snapshot needs a prepared scope"))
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
