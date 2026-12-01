package data

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/jackc/pgx/v5"
)

// PeerField describes a field a schema hook asks the data slice to create on
// another table inside the same schema transaction. The data slice owns the
// row, its expression index, its position, the field count of its table and the
// name uniqueness; the hook owns the domain decision (ticket 02 creates the
// mirror field of a bidirectional relation).
type PeerField struct {
	// TableID is the table the peer field is created in.
	TableID string
	// Input is the definition of the peer field.
	Input FieldInput
	// SourcePropertyKey names the property member the data slice sets to the
	// created peer field id on the source field. An empty key leaves the source
	// definition untouched.
	SourcePropertyKey string
}

// PeerFieldRef names a field a schema hook asks the data slice to delete inside
// the same schema transaction.
type PeerFieldRef struct {
	TableID string
	FieldID string
}

// Hooks are the composition seams later slices use. All of them run inside the
// transaction that changes the schema, so a hook failure rolls the change
// back.
type Hooks struct {
	// TableCreated runs after a table, its primary field and its system fields
	// exist. Ticket 09 creates the default grid view here.
	TableCreated func(ctx context.Context, tx pgx.Tx, table Table, fields []Field) error
	// FieldsReordered runs after the positions are renumbered. Ticket 09
	// rewrites the field order of every view of the table here.
	FieldsReordered func(ctx context.Context, tx pgx.Tx, table Table, fields []Field) error
	// ValidateField runs before a field is inserted or updated. Ticket 11
	// validates the target table of a link field here; ticket 02 rejects a change
	// of an existing bidirectional relation. current is the stored definition on
	// an update and nil on creation, so a hook can tell the two apart.
	ValidateField func(ctx context.Context, tx pgx.Tx, table Table, current *Field, input FieldInput) error
	// FieldCreated runs after a field is inserted and may describe the peer field
	// to create in the same transaction (ticket 02 creates the mirror field of a
	// bidirectional relation).
	FieldCreated func(ctx context.Context, tx pgx.Tx, table Table, field Field) (*PeerField, error)
	// FieldDeleting runs before a field is archived and deleted and may name the
	// peer field to delete in the same transaction (ticket 02 removes the mirror
	// field of a bidirectional relation).
	FieldDeleting func(ctx context.Context, tx pgx.Tx, table Table, field Field) (*PeerFieldRef, error)
	// FieldRestored runs after a field and its archived values are back in place.
	// Ticket 02 rebuilds the relation edges of a restored field here.
	FieldRestored func(ctx context.Context, tx pgx.Tx, table Table, field Field) error
	// PurgeRelations runs before expired tables are physically removed and once
	// per retention run, so a slice can drop the rows that reference them (ticket
	// 02 removes the relation edges that point at a purged table).
	PurgeRelations func(ctx context.Context, tx pgx.Tx, tableIDs []string) error
}

func (h Hooks) tableCreated(ctx context.Context, tx pgx.Tx, table Table, fields []Field) error {
	if h.TableCreated == nil {
		return nil
	}
	return h.TableCreated(ctx, tx, table, fields)
}

func (h Hooks) fieldsReordered(ctx context.Context, tx pgx.Tx, table Table, fields []Field) error {
	if h.FieldsReordered == nil {
		return nil
	}
	return h.FieldsReordered(ctx, tx, table, fields)
}

func (h Hooks) validateField(ctx context.Context, tx pgx.Tx, table Table, current *Field, input FieldInput) error {
	if h.ValidateField == nil {
		return nil
	}
	return h.ValidateField(ctx, tx, table, current, input)
}

func (h Hooks) fieldCreated(ctx context.Context, tx pgx.Tx, table Table, field Field) (*PeerField, error) {
	if h.FieldCreated == nil {
		return nil, nil
	}
	return h.FieldCreated(ctx, tx, table, field)
}

func (h Hooks) fieldDeleting(ctx context.Context, tx pgx.Tx, table Table, field Field) (*PeerFieldRef, error) {
	if h.FieldDeleting == nil {
		return nil, nil
	}
	return h.FieldDeleting(ctx, tx, table, field)
}

func (h Hooks) fieldRestored(ctx context.Context, tx pgx.Tx, table Table, field Field) error {
	if h.FieldRestored == nil {
		return nil
	}
	return h.FieldRestored(ctx, tx, table, field)
}

func (h Hooks) purgeRelations(ctx context.Context, tx pgx.Tx, tableIDs []string) error {
	if h.PurgeRelations == nil {
		return nil
	}
	return h.PurgeRelations(ctx, tx, tableIDs)
}

// attachPeerField runs the creation hook and materializes the peer field it
// describes. The created peer id is recorded in the source definition through
// the property key the hook names, so both sides can find each other.
func (s *Service) attachPeerField(ctx context.Context, tx pgx.Tx, tenantID string, sourceTable Table, source Field) (Field, error) {
	peer, err := s.hooks.fieldCreated(ctx, tx, sourceTable, source)
	if err != nil {
		return Field{}, err
	}
	if peer == nil {
		return source, nil
	}
	// The peer field is a schema change on the target table, so it takes the same
	// first step as every other schema change: lock that table. Without it, two
	// concurrent mirrors read the same max(position) and allocate the same
	// position (fields has no unique constraint on it), which silently makes the
	// display order non-deterministic.
	target, err := s.lockPeerTable(ctx, tx, tenantID, peer.TableID)
	if err != nil {
		if isDeadlock(err) {
			// Two opposite relations take the two table locks in opposite order;
			// the cycle is reported raw so the caller can retry the transaction.
			return Field{}, err
		}
		return Field{}, db.Classify(err)
	}
	if s.limits() != nil {
		if err := s.limits().CheckAdd(tenantID, configsvc.KindFields, int64(target.FieldCount), 1); err != nil {
			return Field{}, err
		}
	}
	position, posErr := maxFieldPosition(ctx, tx, target.ID)
	position, err = db.One("field", position, posErr)
	if err != nil {
		return Field{}, err
	}
	created, err := s.createFieldTx(ctx, tx, target, fieldSpec{Input: peer.Input}, position+1)
	if err != nil {
		return Field{}, err
	}
	if _, err := adjustFieldCount(ctx, tx, target.ID, 1); err != nil {
		return Field{}, err
	}
	if peer.SourcePropertyKey == "" {
		return source, nil
	}
	property := make(map[string]any, len(source.Property)+1)
	for key, value := range source.Property {
		property[key] = value
	}
	property[peer.SourcePropertyKey] = created.ID
	source.Property = property
	if err := updateFieldProperty(ctx, tx, source.ID, property); err != nil {
		return Field{}, err
	}
	return source, nil
}

// deletePeerField physically removes a peer field: the mirror of a bidirectional
// relation is not archived, because it has no meaning without its counterpart.
func (s *Service) deletePeerField(ctx context.Context, tx pgx.Tx, tenantID string, ref PeerFieldRef) error {
	peer, err := fieldByID(ctx, tx, tenantID, ref.TableID, ref.FieldID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := removeFieldValues(ctx, tx, peer.TableID, peer.ID); err != nil {
		return err
	}
	if err := DeleteUniqueValuesForField(ctx, tx, peer.TableID, peer.ID); err != nil {
		return err
	}
	if err := dropFieldIndex(ctx, tx, peer.TableID, peer.ID); err != nil {
		return err
	}
	if err := deleteFieldRow(ctx, tx, tenantID, peer.TableID, peer.ID); err != nil {
		return err
	}
	_, err = adjustFieldCount(ctx, tx, peer.TableID, -1)
	return err
}

// updateFieldProperty rewrites only the property object of a stored field. It is
// the narrow write a hook-generated member needs right after the row exists.
func updateFieldProperty(ctx context.Context, q db.Querier, fieldID string, property map[string]any) error {
	encoded, err := json.Marshal(property)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, "UPDATE fields SET property=$1 WHERE id=$2", string(encoded), fieldID)
	return err
}

// lockPeerTable locks the peer table of a relation inside the schema
// transaction and validates that the table and its application are active. The
// lock statement keeps its raw error: the two table locks of a bidirectional
// relation are taken in the order the request discovers them (source first,
// peer second), so two opposite requests can form a cycle that PostgreSQL
// reports as deadlock_detected, and the caller must be able to recognize it to
// retry instead of returning an opaque 500.
func (s *Service) lockPeerTable(ctx context.Context, tx pgx.Tx, tenantID, tableID string) (Table, error) {
	row, rowErr := tableForUpdate(ctx, tx, tenantID, tableID, false)
	if rowErr != nil {
		if errors.Is(rowErr, pgx.ErrNoRows) {
			return Table{}, errs.NotFound("table")
		}
		return Table{}, rowErr
	}
	if _, appErr := appByID(ctx, tx, tenantID, row.AppID, false); appErr != nil {
		if errors.Is(appErr, pgx.ErrNoRows) {
			return Table{}, errs.NotFound("table")
		}
		return Table{}, appErr
	}
	return row, nil
}
