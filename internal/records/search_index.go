package records

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
)

// SearchIndex is the derived full-table search index of ticket 17. Every write
// path maintains it inside the same transaction, so a committed record is
// searchable immediately and a rolled back one leaves no row (spec D7.3). The
// index is derived from records.data one way: the write path never reads it and
// nothing flows back from the index into a cell.
//
// The index is constructor input (records.Deps.Search); a slice that does not
// exercise search passes an explicit no-op instead of leaving the seam nil.
type SearchIndex interface {
	// IndexRecord replaces the index rows of one record from its stored cells.
	IndexRecord(ctx context.Context, q db.Querier, tableID, recordID string, fields []data.Field, cellData map[string]any, at time.Time) error
	// DropRecord removes every index row of one record.
	DropRecord(ctx context.Context, q db.Querier, tableID, recordID string) error
}

// maintainSearchIndex updates the derived index of one written record inside
// the write transaction. A write that fails after this point rolls the rows back
// with the record, which is why the call is in the transaction and not after it.
// The index is constructor input (search does not import this package), so the
// write path cannot reach here with the seam unset.
func (sess *writeSession) maintainSearchIndex(ctx context.Context, record Record) error {
	return sess.s.search.IndexRecord(ctx, sess.tx, sess.table.ID, record.ID, sess.set.list, record.Data, sess.now)
}

// dropSearchIndex removes the derived index rows of one record inside the write
// transaction (delete).
func (sess *writeSession) dropSearchIndex(ctx context.Context, recordID string) error {
	return sess.s.search.DropRecord(ctx, sess.tx, sess.table.ID, recordID)
}
