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
// The zero value (Service without SetSearchIndex) keeps the M1 behaviour of no
// index, which is what a slice test that only exercises the write path wants.
type SearchIndex interface {
	// IndexRecord replaces the index rows of one record from its stored cells.
	IndexRecord(ctx context.Context, q db.Querier, tableID, recordID string, fields []data.Field, cellData map[string]any, at time.Time) error
	// DropRecord removes every index row of one record.
	DropRecord(ctx context.Context, q db.Querier, tableID, recordID string) error
}

// SetSearchIndex installs the late-bound search index of the write path.
func (s *Service) SetSearchIndex(index SearchIndex) {
	if index != nil {
		s.search = index
	}
}

// maintainSearchIndex updates the derived index of one written record inside
// the write transaction. A write that fails after this point rolls the rows back
// with the record, which is why the call is in the transaction and not after it.
func (sess *writeSession) maintainSearchIndex(ctx context.Context, record Record) error {
	if sess.s.search == nil {
		return nil
	}
	return sess.s.search.IndexRecord(ctx, sess.tx, sess.table.ID, record.ID, sess.set.list, record.Data, sess.now)
}

// dropSearchIndex removes the derived index rows of one record inside the write
// transaction (delete).
func (sess *writeSession) dropSearchIndex(ctx context.Context, recordID string) error {
	if sess.s.search == nil {
		return nil
	}
	return sess.s.search.DropRecord(ctx, sess.tx, sess.table.ID, recordID)
}
