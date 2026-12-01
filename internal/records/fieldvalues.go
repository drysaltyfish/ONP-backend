package records

import (
	"context"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
)

// FieldValueValidator is the composition seam a field type uses when its value
// can only be validated against the database. Ticket 11 checks that a link
// target exists, is not deleted, belongs to the same tenant and application and
// falls inside the caller's read scope.
//
// Prepare runs before the write transaction opens. Resolving the authorization
// of the target tables uses the pool, and a pool query issued from inside a
// write transaction (which already holds the table row lock) can deadlock the
// pool under concurrent writes; Validate therefore runs inside the transaction
// and receives only its handle.
//
// A validation error rolls the whole record or batch back: the write path never
// commits a record whose value it could not verify.
type FieldValueValidator interface {
	Prepare(ctx context.Context, table data.Table, fields []data.Field) (FieldValueCheck, error)
}

// FieldValueCheck is one prepared validation, bound to a single write
// transaction and its caller.
type FieldValueCheck interface {
	// Validate inspects the normalized values of one record write. Fields the
	// write did not touch are absent; an explicit null is present with a nil
	// value. It must not write.
	Validate(ctx context.Context, q db.Querier, tenantID, tableID string, values map[string]any) error
}

// prepareFieldValues prepares the value check of one write transaction. It runs
// before the transaction opens so the validator may use the pool. The validator
// is cycle-bound (link imports this package) and Ready refuses a graph that
// serves without it, so there is no unconfigured state to skip here.
func (s *Service) prepareFieldValues(ctx context.Context, table data.Table, fields []data.Field) (FieldValueCheck, error) {
	return s.fieldValues.Prepare(ctx, table, fields)
}

// validateFieldValues runs the prepared check inside the write transaction. It
// goes through the session's querier like every other read of the shared write
// path: the transaction for a write, the pool for a preview. Handing a preview
// the (absent) transaction panicked the link check with a nil querier, which is
// why the dry run of a record with a link value answered 500.
func (sess *writeSession) validateFieldValues(ctx context.Context, values map[string]any) error {
	if sess.fieldCheck == nil || len(values) == 0 {
		return nil
	}
	return sess.fieldCheck.Validate(ctx, sess.q, sess.table.TenantID, sess.table.ID, values)
}
