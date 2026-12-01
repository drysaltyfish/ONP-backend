package records

import (
	"context"
	"errors"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
)

// ReadScope is one resolved read context of a table: the active table, its
// active fields, the caller's effective authorization (which carries the row
// predicate and the readable field set) and the subject it was resolved for.
//
// Ticket 08 builds its query pipeline on it so the single-record read, the
// list, the filtered query, the view readers (09) and the collaboration
// snapshot (10) all authorize and trim through the same description.
type ReadScope struct {
	Table  data.Table
	Fields []data.Field
	Desc   policy.Description
	Sub    policy.Subject
}

// ReadScope resolves the read context of one table for record:read. A table
// that is missing, belongs to another tenant or whose application is deleted
// is a 404; a denied authorization keeps its own 403.
func (s *Service) ReadScope(ctx context.Context, tableID string) (ReadScope, error) {
	sub, table, set, desc, err := s.readContext(ctx, tableID, policy.PermRecordRead)
	if err != nil {
		return ReadScope{}, err
	}
	return ReadScope{Table: table, Fields: set.list, Desc: desc, Sub: sub}, nil
}

// GetRecord is the read entry ticket 08 reuses: it authorizes record:read,
// hides a row outside the caller's read scope as 404 (existence is not leaked)
// and trims the fields the caller may not read.
func (s *Service) GetRecord(ctx context.Context, tableID, recordID string) (Record, error) {
	scope, err := s.ReadScope(ctx, tableID)
	if err != nil {
		return Record{}, err
	}
	return s.GetRecordInScope(ctx, scope, recordID)
}

// GetRecordInScope reads one record inside an already resolved read scope. The
// row must be inside the scope's row predicate, otherwise it is a 404.
func (s *Service) GetRecordInScope(ctx context.Context, scope ReadScope, recordID string) (Record, error) {
	record, err := recordByID(ctx, s.pool, scope.Sub.TenantID, scope.Table.ID, recordID, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Record{}, errNotFound("record")
		}
		return Record{}, errs.Internal(err)
	}
	if !matchesPredicate(s.registry, newFieldSet(scope.Fields).byID, record.Data, scope.Desc.RowPredicate) {
		return Record{}, errNotFound("record")
	}
	sess := &writeSession{s: s, table: scope.Table, set: newFieldSet(scope.Fields), sub: scope.Sub, desc: scope.Desc}
	return sess.render(record), nil
}

// RecordColumns is the column list of one records row, in scan order. The read
// path of ticket 08 selects and decodes rows with it instead of duplicating the
// column layout of the write path.
const RecordColumns = recordColumns

// RowScanner is satisfied by pgx.Rows and pgx.Row.
type RowScanner interface {
	Scan(dest ...any) error
}

// ScanRecord decodes one records row selected with RecordColumns.
func ScanRecord(row RowScanner) (Record, error) { return scanRecord(row) }
