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

// relationValueKinds are the stored value kinds whose cell is a cache of the
// relation edge table: a link cell holds one target id, a duplex cell an
// ordered id array. They are the kinds the link slice registers for its field
// types; records names them because it cannot import that slice (link imports
// this package), and the predicate engine already classifies relation cells by
// the same kinds.
var relationValueKinds = []fieldtype.ValueKind{fieldtype.KindLinkID, fieldtype.KindLinkIDs}

// hasRelationFields reports whether the table stores any cell derived from the
// relation edge table, which is the condition under which the dry run cannot
// answer the derived value.
func (sess *writeSession) hasRelationFields() bool {
	for _, field := range sess.set.list {
		kind := sess.s.registry.Kind(field.Type)
		for _, relation := range relationValueKinds {
			if kind == relation {
				return true
			}
		}
	}
	return false
}
