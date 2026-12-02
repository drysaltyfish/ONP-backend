package records

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
)

// RelationMaintainer is the composition seam a field type uses when its value is
// derived from the relation edge table (ticket 02). The edge table is the source
// of truth of a relation, so a write never stores the submitted set directly: the
// maintenance writes and deletes the edges first and then derives the cell value
// from them, inside the same write transaction. Writing the edges and the
// snapshot in one place is what keeps them from disagreeing.
//
// Prepare runs before the write transaction opens; Apply runs inside it, after
// the field value validation, and receives only the transaction handle.
type RelationMaintainer interface {
	Prepare(ctx context.Context, table data.Table, fields []data.Field) (RelationMaintenance, error)
}

// RelationMaintenance is one prepared relation maintenance, bound to a single
// write transaction.
type RelationMaintenance interface {
	// Apply writes and deletes the edges of the relation fields present in one
	// record write and returns the derived cell values. A nil value clears the
	// cell. Fields the write did not touch are absent.
	Apply(ctx context.Context, q db.Querier, table data.Table, recordID string, at time.Time, values map[string]any) (map[string]any, error)
}

// prepareRelations prepares the relation maintenance of one write transaction. It
// runs before the transaction opens, like the field value check. The maintainer
// is constructor input (it has no dependency cycle), so a write path never
// reaches this point with the seam unset; the returned maintenance is nil for
// a table without relation fields.
func (s *Service) prepareRelations(ctx context.Context, table data.Table, fields []data.Field) (RelationMaintenance, error) {
	return s.relations.Prepare(ctx, table, fields)
}

// maintainRelations runs the relation maintenance of one record write and
// returns the derived cell values, which replace the submitted ones.
//
// It is the write transaction that makes the result knowable: Apply reads and
// writes the edge table, so it only ever runs on the real write path, where
// sess.tx is the transaction that holds the table row lock. The dry run skips
// step 6 of apply altogether (ModePreview writes no edge) and reports the gap
// in the response warnings instead.
func (sess *writeSession) maintainRelations(ctx context.Context, recordID string, values map[string]any) (map[string]any, error) {
	if sess.relations == nil || len(values) == 0 {
		return nil, nil
	}
	return sess.relations.Apply(ctx, sess.tx, sess.table, recordID, sess.now, values)
}

// hasRelationFields reports whether the table stores any cell derived from the
// relation edge table, which is the condition under which the dry run cannot
// answer the derived value.
//
// The test is the stored value kind, not the field type name: a link cell holds
// one target id and a duplex cell an ordered id array, and those are the kinds
// the link slice registers for its two types. records cannot import that slice
// (link imports this package), so it classifies cells by the kinds the
// predicate engine already uses for relation values.
func (sess *writeSession) hasRelationFields() bool {
	for _, field := range sess.set.list {
		switch sess.s.registry.Kind(field.Type) {
		case fieldtype.KindLinkID, fieldtype.KindLinkIDs:
			return true
		}
	}
	return false
}
