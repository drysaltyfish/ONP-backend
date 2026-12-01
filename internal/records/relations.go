package records

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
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

// SetRelationMaintainer installs the late-bound relation maintenance after
// composition. The zero value stores the submitted values unchanged.
func (s *Service) SetRelationMaintainer(m RelationMaintainer) { s.relations = m }

// prepareRelations prepares the relation maintenance of one write transaction. It
// runs before the transaction opens, like the field value check.
func (s *Service) prepareRelations(ctx context.Context, table data.Table, fields []data.Field) (RelationMaintenance, error) {
	if s.relations == nil {
		return nil, nil
	}
	return s.relations.Prepare(ctx, table, fields)
}

// maintainRelations runs the relation maintenance of one record write and
// returns the derived cell values, which replace the submitted ones.
func (sess *writeSession) maintainRelations(ctx context.Context, recordID string, values map[string]any) (map[string]any, error) {
	if sess.relations == nil || len(values) == 0 {
		return nil, nil
	}
	return sess.relations.Apply(ctx, sess.tx, sess.table, recordID, sess.now, values)
}

// applyDerived replaces the values of the derived relation fields in target.
func applyDerived(target, derived map[string]any) {
	for fieldID, value := range derived {
		if value == nil {
			delete(target, fieldID)
			continue
		}
		target[fieldID] = value
	}
}
