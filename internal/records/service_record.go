package records

import (
	"context"
	"net/http"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
)

// CreateRecord creates one record through the single write path and returns
// the payload trimmed to the caller's readable fields.
func (s *Service) CreateRecord(ctx context.Context, tableID string, in RecordWrite) (Record, error) {
	var out Record
	err := s.runWrite(ctx, tableID, policy.PermRecordCreate, func(sess *writeSession) error {
		record, err := sess.createOne(ctx, in.Data)
		if err != nil {
			return err
		}
		out = sess.render(record)
		sess.respond(http.StatusCreated, out)
		return nil
	})
	if err != nil {
		return Record{}, err
	}
	return out, nil
}

// UpdateRecord applies a strict optimistic-lock update: the version is
// mandatory, a mismatch is a 409 and nothing is overwritten.
func (s *Service) UpdateRecord(ctx context.Context, tableID, recordID string, in RecordWrite) (Record, error) {
	var out Record
	err := s.runWrite(ctx, tableID, policy.PermRecordUpdate, func(sess *writeSession) error {
		record, err := sess.updateOne(ctx, recordID, in.Data, in.Version)
		if err != nil {
			return err
		}
		out = sess.render(record)
		sess.respond(http.StatusOK, out)
		return nil
	})
	if err != nil {
		return Record{}, err
	}
	return out, nil
}

// DeleteRecord soft deletes one record. An optional version keeps the delete
// optimistic; a repeated delete is idempotent.
func (s *Service) DeleteRecord(ctx context.Context, tableID, recordID string, version *int64) error {
	return s.runWrite(ctx, tableID, policy.PermRecordDelete, func(sess *writeSession) error {
		if _, _, err := sess.deleteOne(ctx, recordID, version); err != nil {
			return err
		}
		sess.respond(http.StatusNoContent, nil)
		return nil
	})
}

// RestoreRecord restores a record deleted within the restore window and keeps
// its version continuous.
func (s *Service) RestoreRecord(ctx context.Context, tableID, recordID string) (Record, error) {
	var out Record
	err := s.runWrite(ctx, tableID, policy.PermRecordUpdate, func(sess *writeSession) error {
		record, _, err := sess.restoreOne(ctx, recordID)
		if err != nil {
			return err
		}
		out = sess.render(record)
		sess.respond(http.StatusOK, out)
		return nil
	})
	if err != nil {
		return Record{}, err
	}
	return out, nil
}

// GetRecord is the read entry later slices reuse: it authorizes record:read,
// hides a row outside the caller's read scope as 404 (existence is not leaked)
// and trims the fields the caller may not read.
func (s *Service) GetRecord(ctx context.Context, tableID, recordID string) (Record, error) {
	sub, table, set, desc, err := s.readContext(ctx, tableID, policy.PermRecordRead)
	if err != nil {
		return Record{}, err
	}
	record, err := recordByID(ctx, s.pool, sub.TenantID, table.ID, recordID, false)
	if err != nil {
		if isNoRows(err) {
			return Record{}, errNotFound("record")
		}
		return Record{}, errs.Internal(err)
	}
	if !matchesPredicate(s.registry, set.byID, record.Data, desc.RowPredicate) {
		return Record{}, errNotFound("record")
	}
	sess := &writeSession{s: s, table: table, set: set, sub: sub, desc: desc}
	return sess.render(record), nil
}

// readContext resolves the caller, the active table, its fields and the
// effective authorization for one read permission.
func (s *Service) readContext(ctx context.Context, tableID string, perm policy.Permission) (policy.Subject, data.Table, fieldSet, policy.Description, error) {
	return s.writeContext(ctx, tableID, perm)
}
