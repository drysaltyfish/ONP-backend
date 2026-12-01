package data

import (
	"context"

	"github.com/jackc/pgx/v5"
)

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
