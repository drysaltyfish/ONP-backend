package link

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/jackc/pgx/v5"
)

// FieldValidator validates a relation field definition inside the schema
// transaction the data slice already opened: the target table must exist, not
// be deleted, and belong to the same tenant and the same application.
//
// current is the stored definition on an update and nil on creation, so the
// validator can reject a change of an existing definition (a bidirectional
// relation is bound to its target table and to its mirror field).
type FieldValidator struct{}

// NewFieldValidator builds the definition-time validator.
func NewFieldValidator() *FieldValidator { return &FieldValidator{} }

// Hooks returns the data-model hooks of the link slice. Root composition merges
// this value with the other slices' hooks field by field, so installing link
// never removes the default-view hooks of ticket 09.
func (v *FieldValidator) Hooks() data.Hooks {
	return data.Hooks{ValidateField: v.ValidateField}
}

// ValidateField rejects a relation field whose target table is missing, deleted,
// from another tenant or from another application. Other field types pass
// through untouched.
//
// The data slice calls this hook when a field definition is created or when a
// patch changes its type or property, never for a rename of an existing field:
// a field whose target table was deleted afterwards must stay editable (and
// deletable) so the operator can repair or remove it.
func (v *FieldValidator) ValidateField(ctx context.Context, tx pgx.Tx, table data.Table, current *data.Field, input data.FieldInput) error {
	switch input.Type {
	case fieldtype.Link:
		return validateRelationTarget(ctx, tx, table, input)
	case fieldtype.DuplexLink:
		if current != nil && current.Type == fieldtype.DuplexLink {
			// The mirror field of the peer table and the stored edges are bound to
			// this definition, so it is replaced, never edited. Renaming and
			// describing it stay allowed: they do not reach this hook.
			return errs.Fields("a bidirectional relation cannot change its property", []map[string]any{
				errs.FieldError("property", "delete the field and create it again to change its target table"),
			})
		}
		return validateRelationTarget(ctx, tx, table, input)
	case fieldtype.Lookup:
		// A lookup definition is bound to a relation field and to a target
		// field. It is computed on read, so unlike a bidirectional relation it
		// may change its property afterwards.
		return validateLookupDefinition(ctx, tx, table, input)
	default:
		return nil
	}
}

// validateRelationTarget checks the target table of one relation definition.
func validateRelationTarget(ctx context.Context, tx pgx.Tx, table data.Table, input data.FieldInput) error {
	target, ok := input.Property[PropertyTargetTableID].(string)
	if !ok || strings.TrimSpace(target) == "" {
		return errTargetProperty("target_table_id is required")
	}
	if !idgen.Valid(target) {
		return errTargetProperty("must be a data table id")
	}
	var tableDeleted, appDeleted *time.Time
	err := tx.QueryRow(ctx,
		"SELECT t.deleted_at, a.deleted_at FROM tables t JOIN apps a ON a.id = t.app_id "+
			"WHERE t.id=$1 AND t.tenant_id=$2 AND t.app_id=$3",
		target, table.TenantID, table.AppID).Scan(&tableDeleted, &appDeleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return errTargetProperty("target table does not exist in this application")
	}
	if _, err := db.One("table", tableDeleted, err); err != nil {
		return err
	}
	if tableDeleted != nil {
		return errTargetProperty("target table is deleted")
	}
	if appDeleted != nil {
		return errTargetProperty("the target table application is deleted")
	}
	return nil
}

// errTargetProperty reports a rejected target table as the canonical 422 that
// names the property attribute, so a client can point at the field it must fix.
func errTargetProperty(reason string) *errs.Error {
	return errs.Fields("invalid link field property", []map[string]any{
		errs.FieldError("property."+PropertyTargetTableID, reason),
	})
}
