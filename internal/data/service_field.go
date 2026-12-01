package data

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

// ListFields lists the active fields of one table in display order.
func (s *Service) ListFields(ctx context.Context, tableID string) ([]Field, error) {
	_, table, err := s.tableForRead(ctx, tableID)
	if err != nil {
		return nil, err
	}
	return s.FieldsForTable(ctx, s.pool, table.ID)
}

// FieldsForTable loads the active fields of a table. Ticket 07 uses it on the
// write path to validate and normalize submitted values.
func (s *Service) FieldsForTable(ctx context.Context, q db.Querier, tableID string) ([]Field, error) {
	listed, listErr := fieldsByTable(ctx, q, tableID)
	fields, err := db.One("field", listed, listErr)
	if err != nil {
		return nil, err
	}
	if fields == nil {
		fields = []Field{}
	}
	return fields, nil
}

// Field loads one active field of a table.
func (s *Service) Field(ctx context.Context, q db.Querier, tenantID, tableID, fieldID string) (Field, error) {
	row, rowErr := fieldByID(ctx, q, tenantID, tableID, fieldID)
	field, err := db.One("field", row, rowErr)
	if err != nil {
		return Field{}, err
	}
	return field, nil
}

// LockTable locks a table row and validates that the table and its application
// are active. It is the first step of every schema or record mutation.
func (s *Service) LockTable(ctx context.Context, q db.Querier, tenantID, tableID string) (Table, error) {
	row, rowErr := tableForUpdate(ctx, q, tenantID, tableID, false)
	table, err := db.One("table", row, rowErr)
	if err != nil {
		return Table{}, err
	}
	appRow, appErr := appByID(ctx, q, tenantID, table.AppID, false)
	if _, err := db.One("table", appRow, appErr); err != nil {
		return Table{}, err
	}
	return table, nil
}

// CreateField appends one field to a table, creates its expression index,
// increments field_count and writes the audit event (F-MDL-005).
func (s *Service) CreateField(ctx context.Context, tableID string, in FieldInput) (Field, error) {
	sub, table, err := s.tableForManage(ctx, tableID)
	if err != nil {
		return Field{}, err
	}
	var field Field
	// A bidirectional relation locks the peer table inside this transaction, and
	// the peer is only known after the source table is already locked, so two
	// requests creating A->B and B->A take the two locks in opposite order.
	// PostgreSQL aborts one of them with deadlock_detected; the retry runs after
	// the winner has committed (or the cycle has been broken) and succeeds.
	for attempt := 0; ; attempt++ {
		field = Field{}
		txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
			locked, err := s.LockTable(ctx, tx, sub.TenantID, table.ID)
			if err != nil {
				return err
			}
			if s.limits() != nil {
				if err := s.limits().CheckAdd(sub.TenantID, configsvc.KindFields, int64(locked.FieldCount), 1); err != nil {
					return err
				}
			}
			if err := s.hooks.validateField(ctx, tx, locked, nil, in); err != nil {
				return err
			}
			position, positionErr := maxFieldPosition(ctx, tx, locked.ID)
			position, err = db.One("field", position, positionErr)
			if err != nil {
				return err
			}
			created, err := s.createFieldTx(ctx, tx, locked, fieldSpec{Input: in}, position+1)
			if err != nil {
				return err
			}
			// The creation hook may create the mirror field of a bidirectional
			// relation and record its id in this definition, all in this transaction.
			created, err = s.attachPeerField(ctx, tx, sub.TenantID, locked, created)
			if err != nil {
				return err
			}
			if _, err := adjustFieldCount(ctx, tx, locked.ID, 1); err != nil {
				return err
			}
			if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
				TenantID: sub.TenantID, Action: "field.create", ResourceType: "field", ResourceID: created.ID,
				After: map[string]any{"table_id": created.TableID, "name": created.Name, "type": string(created.Type)},
			}); err != nil {
				return err
			}
			if err := idempotency.CompleteJSONInTx(ctx, tx, 201, created); err != nil {
				return err
			}
			field = created
			return nil
		})
		if attempt == 0 && isDeadlock(txErr) {
			continue
		}
		field, err = db.One("field", field, txErr)
		if err != nil {
			return Field{}, err
		}
		return field, nil
	}
}

// UpdateField applies a field patch: name, description, property, options,
// required, unique and a whitelisted type conversion (F-MDL-006).
func (s *Service) UpdateField(ctx context.Context, tableID, fieldID string, patch FieldPatch) (Field, error) {
	sub, table, err := s.tableForManage(ctx, tableID)
	if err != nil {
		return Field{}, err
	}
	var updated Field
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		locked, err := s.LockTable(ctx, tx, sub.TenantID, table.ID)
		if err != nil {
			return err
		}
		row, rowErr := fieldByID(ctx, tx, sub.TenantID, tableID, fieldID)
		current, err := db.One("field", row, rowErr)
		if err != nil {
			return err
		}

		target, err := applyFieldPatch(current, patch)
		if err != nil {
			return err
		}
		if target.Type != current.Type {
			// A type change starts from the target type's defaults: the source
			// property and options do not apply to the new type.
			if patch.Property == nil || string(patch.Property) == "null" {
				target.Property = nil
			}
			if patch.Options == nil {
				target.Options = []fieldtype.Option{}
			}
		}
		if current.System {
			if err := ensureSystemFieldUnchanged(current, target); err != nil {
				return err
			}
		}
		if target.Type != current.Type {
			if s.registry.IsSystem(target.Type) {
				return errReadOnlyField("a field cannot be converted to a system type")
			}
			if current.IsPrimary && !s.registry.CanBePrimary(target.Type) {
				return errConversionRefused(fieldID, string(current.Type), string(target.Type),
					"the primary field only accepts text, number, date, phone or url")
			}
			if !s.registry.CanConvert(current.Type, target.Type) {
				return errConversionRefused(fieldID, string(current.Type), string(target.Type),
					"conversion from "+string(current.Type)+" to "+string(target.Type)+" is not allowed")
			}
		}
		if err := s.checkPropertyTransition(current, target); err != nil {
			return err
		}
		allowEmptyOptions := patch.Options == nil && current.Type != target.Type &&
			(target.Type == fieldtype.SingleSelect || target.Type == fieldtype.MultiSelect)
		target, err = s.validateFieldDefinition(ctx, table, target, &current, allowEmptyOptions)
		if err != nil {
			return err
		}
		if target.Type != current.Type || !reflect.DeepEqual(target.Property, current.Property) {
			// A definition change re-runs the slice hooks (ticket 11 validates the
			// link target table here). Renaming or re-flagging an existing field is
			// not a definition change: a field whose target table was deleted
			// afterwards must stay editable so the operator can repair it.
			if err := s.hooks.validateField(ctx, tx, locked, &current, fieldInputOf(target)); err != nil {
				return err
			}
		}

		definitionChanged := target.Type != current.Type ||
			!reflect.DeepEqual(target.Property, current.Property) ||
			!reflect.DeepEqual(target.Options, current.Options)
		if definitionChanged {
			result, err := s.convertFieldValues(ctx, tx, current, target)
			if err != nil {
				return err
			}
			if len(result.Conflicts) > 0 {
				return errConversionFailed(fieldID, string(current.Type), string(target.Type), result.Conflicts)
			}
			if err := rewriteValues(ctx, tx, current.ID, result); err != nil {
				return err
			}
			target.Options = result.Options
			if (target.Type == fieldtype.SingleSelect || target.Type == fieldtype.MultiSelect) && len(result.Options) == 0 {
				return errValidation("a select field needs at least one option", []map[string]any{
					fieldDiagnostic("options", "a select field needs at least one option"),
				})
			}
		}
		if err := s.ensureFieldIndex(ctx, tx, target); err != nil {
			return err
		}
		if target.Unique {
			if err := s.rebuildUniqueValues(ctx, tx, target); err != nil {
				return err
			}
		} else if current.Unique {
			if err := DeleteUniqueValuesForField(ctx, tx, target.TableID, target.ID); err != nil {
				return err
			}
		}
		if target.Required && !current.Required {
			missing, err := recordsMissingField(ctx, tx, target.TableID, target.ID)
			if err != nil {
				return err
			}
			if missing > 0 {
				return errValidation("cannot require a field with empty values", []map[string]any{
					fieldDiagnostic("required", "the field still has empty values in existing records"),
				})
			}
		}
		target.UpdatedAt = s.now()
		if err := updateFieldRow(ctx, tx, target); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "fields_table_name_key" {
				return errFieldNameConflict()
			}
			return err
		}
		action := "field.update"
		if target.Type != current.Type {
			action = "field.convert"
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: action, ResourceType: "field", ResourceID: target.ID,
			Before: map[string]any{"name": current.Name, "type": string(current.Type)},
			After:  map[string]any{"table_id": target.TableID, "name": target.Name, "type": string(target.Type)},
		}); err != nil {
			return err
		}
		updated = target
		return nil
	})
	updated, err = db.One("field", updated, txErr)
	if err != nil {
		return Field{}, err
	}
	return updated, nil
}

// DeleteField archives the definition and every stored value, removes the key
// from the records and drops the field (F-MDL-007).
func (s *Service) DeleteField(ctx context.Context, tableID, fieldID string) error {
	sub, table, err := s.tableForManage(ctx, tableID)
	if err != nil {
		return err
	}
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		locked, err := s.LockTable(ctx, tx, sub.TenantID, table.ID)
		if err != nil {
			return err
		}
		row, rowErr := fieldByID(ctx, tx, sub.TenantID, tableID, fieldID)
		current, err := db.One("field", row, rowErr)
		if err != nil {
			return err
		}
		if current.IsPrimary {
			return errIndexLocked("the primary field cannot be deleted")
		}
		if current.System {
			return errReadOnlyField("system fields cannot be deleted")
		}
		// The deleting hook runs first: it drops the stored relation edges of the
		// field and may name the peer field to delete in this transaction (the
		// mirror of a bidirectional relation).
		peer, err := s.hooks.fieldDeleting(ctx, tx, locked, current)
		if err != nil {
			return err
		}
		if peer != nil {
			if err := s.deletePeerField(ctx, tx, sub.TenantID, *peer); err != nil {
				return err
			}
		}
		now := s.now()
		archiveID := s.ids.New()
		if err := insertDeletedField(ctx, tx, current, archiveID, now, now.Add(RestoreWindow)); err != nil {
			return err
		}
		if err := archiveFieldValues(ctx, tx, archiveID, current.TableID, current.ID); err != nil {
			return err
		}
		if err := removeFieldValues(ctx, tx, current.TableID, current.ID); err != nil {
			return err
		}
		if err := DeleteUniqueValuesForField(ctx, tx, current.TableID, current.ID); err != nil {
			return err
		}
		if err := dropFieldIndex(ctx, tx, current.TableID, current.ID); err != nil {
			return err
		}
		if err := deleteFieldRow(ctx, tx, sub.TenantID, current.TableID, current.ID); err != nil {
			return err
		}
		if _, err := adjustFieldCount(ctx, tx, current.TableID, -1); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "field.delete", ResourceType: "field", ResourceID: current.ID,
			Before: map[string]any{"table_id": current.TableID, "name": current.Name},
		}); err != nil {
			return err
		}
		return nil
	})
	if _, err = db.One("field", Field{}, txErr); err != nil {
		return err
	}
	return nil
}

// RestoreField restores a field deleted within the restore window, including
// its archived values (F-MDL-007).
func (s *Service) RestoreField(ctx context.Context, tableID, fieldID string) (Field, error) {
	sub, table, err := s.tableForManage(ctx, tableID)
	if err != nil {
		return Field{}, err
	}
	var restored Field
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		locked, err := s.LockTable(ctx, tx, sub.TenantID, table.ID)
		if err != nil {
			return err
		}
		archived, archiveID, purgeAfter, archErr := archivedFieldByFieldID(ctx, tx, sub.TenantID, tableID, fieldID)
		if errors.Is(archErr, pgx.ErrNoRows) {
			return errNotFound("field")
		}
		archived, archErr = db.One("field", archived, archErr)
		if archErr != nil {
			return archErr
		}
		if s.now().After(purgeAfter) {
			return errNotFound("field")
		}
		existing, existingErr := fieldByID(ctx, tx, sub.TenantID, tableID, fieldID)
		if existingErr == nil {
			restored = existing
			return nil
		}
		if !errors.Is(existingErr, pgx.ErrNoRows) {
			_, existingErr = db.One("field", Field{}, existingErr)
			return existingErr
		}
		if s.limits() != nil {
			if err := s.limits().CheckAdd(sub.TenantID, configsvc.KindFields, int64(locked.FieldCount), 1); err != nil {
				return err
			}
		}
		position, positionErr := maxFieldPosition(ctx, tx, tableID)
		position, positionErr = db.One("field", position, positionErr)
		if positionErr != nil {
			return positionErr
		}
		archived.Position = position + 1
		archived.UpdatedAt = s.now()
		if err := insertField(ctx, tx, archived); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "fields_table_name_key" {
				return errFieldNameConflict()
			}
			return err
		}
		if err := s.ensureFieldIndex(ctx, tx, archived); err != nil {
			return err
		}
		if err := restoreFieldValues(ctx, tx, archiveID, fieldID); err != nil {
			return err
		}
		if archived.Unique {
			if err := s.rebuildUniqueValues(ctx, tx, archived); err != nil {
				return err
			}
		}
		if err := deleteArchivedField(ctx, tx, archiveID); err != nil {
			return err
		}
		if _, err := adjustFieldCount(ctx, tx, tableID, 1); err != nil {
			return err
		}
		// A restored relation field rebuilds its edges from the restored values
		// (the edges were dropped when the definition went away).
		if err := s.hooks.fieldRestored(ctx, tx, table, archived); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "field.restore", ResourceType: "field", ResourceID: archived.ID,
			After: map[string]any{"table_id": tableID, "name": archived.Name},
		}); err != nil {
			return err
		}
		restored = archived
		return nil
	})
	restored, err = db.One("field", restored, txErr)
	if err != nil {
		return Field{}, err
	}
	return restored, nil
}

// ReorderFields rewrites the position of every active field from a complete
// permutation (F-MDL-008).
func (s *Service) ReorderFields(ctx context.Context, tableID string, ids []string) ([]Field, error) {
	sub, table, err := s.tableForManage(ctx, tableID)
	if err != nil {
		return nil, err
	}
	var reordered []Field
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := s.LockTable(ctx, tx, sub.TenantID, table.ID); err != nil {
			return err
		}
		listed, listErr := fieldsByTable(ctx, tx, tableID)
		active, err := db.One("field", listed, listErr)
		if err != nil {
			return err
		}
		if err := validatePermutation(active, ids); err != nil {
			return err
		}
		for _, field := range active {
			if field.IsPrimary && indexOf(ids, field.ID) != 0 {
				return errIndexLocked("the primary field cannot be moved")
			}
		}
		if err := updateFieldPositions(ctx, tx, tableID, ids); err != nil {
			return err
		}
		next, nextErr := fieldsByTable(ctx, tx, tableID)
		reordered, nextErr = db.One("field", next, nextErr)
		if nextErr != nil {
			return nextErr
		}
		if err := s.hooks.fieldsReordered(ctx, tx, table, reordered); err != nil {
			return err
		}
		idsSnapshot := append([]string(nil), ids...)
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "field.reorder", ResourceType: "field", ResourceID: tableID,
			After: map[string]any{"table_id": tableID, "field_ids": idsSnapshot},
		}); err != nil {
			return err
		}
		return nil
	})
	reordered, err = db.One("field", reordered, txErr)
	if err != nil {
		return nil, err
	}
	return reordered, nil
}

// --- helpers ---

// applyFieldPatch overlays the present members of a patch on a field.
func applyFieldPatch(current Field, patch FieldPatch) (Field, error) {
	target := current
	if name, ok := patch.Name.Get(); ok {
		target.Name = name
	}
	if patch.Description.Set {
		target.Description = patch.Description.Value
	}
	if patch.Type != nil {
		target.Type = *patch.Type
	}
	if patch.Required != nil {
		target.Required = *patch.Required
	}
	if patch.Unique != nil {
		target.Unique = *patch.Unique
	}
	if patch.Options != nil {
		target.Options = *patch.Options
	}
	if patch.Property != nil && string(patch.Property) != "null" {
		var property map[string]any
		if err := json.Unmarshal(patch.Property, &property); err != nil {
			return Field{}, errValidation("property must be an object", []map[string]any{
				fieldDiagnostic("property", "property must be an object"),
			})
		}
		target.Property = property
	}
	return target, nil
}

// ensureSystemFieldUnchanged rejects structural edits of a server-maintained
// field; renames and description edits stay allowed.
func ensureSystemFieldUnchanged(current, target Field) error {
	if target.Type != current.Type {
		return errReadOnlyField("system fields cannot change their type")
	}
	if target.Required != current.Required || target.Unique != current.Unique {
		return errReadOnlyField("system fields cannot change their required or unique flag")
	}
	if !reflect.DeepEqual(target.Property, current.Property) || !reflect.DeepEqual(target.Options, current.Options) {
		return errReadOnlyField("system fields cannot change their property or options")
	}
	return nil
}

// checkPropertyTransition enforces the whitelisted property transitions of a
// same-type update: number precision may only increase, a date-time field
// cannot silently drop its time part, and a single user field only widens to
// multiple.
func (s *Service) checkPropertyTransition(current, target Field) error {
	if current.Type != target.Type {
		return nil
	}
	switch target.Type {
	case fieldtype.Number:
		before, after := precisionOf(current.Property), precisionOf(target.Property)
		if after < before {
			return errTypeMismatch("number precision can only increase")
		}
	case fieldtype.Date:
		before, _ := current.Property["format"].(string)
		after, _ := target.Property["format"].(string)
		if before == "datetime" && after == "date" {
			return errTypeMismatch("a date-time field cannot change to date only")
		}
	case fieldtype.User:
		before := current.Property["multiple"] == true
		after := target.Property["multiple"] == true
		if before && !after {
			return errTypeMismatch("a multiple user field cannot change to a single user field")
		}
	}
	return nil
}

func precisionOf(property map[string]any) int64 {
	value, _ := fieldtype.NumberOf(property["precision"])
	return value
}

// validateFieldDefinition checks and canonicalizes everything a field
// definition needs: name, type, property, options, required, unique and the
// primary-field restrictions.
func (s *Service) validateFieldDefinition(ctx context.Context, table Table, field Field, existing *Field, allowEmptyOptions bool) (Field, error) {
	name, err := normalizeName(field.Name)
	if err != nil {
		return Field{}, err
	}
	field.Name = name
	if field.Type == "" {
		return Field{}, errValidation("type is required", []map[string]any{fieldDiagnostic("type", "type is required")})
	}
	if !s.registry.Exists(field.Type) {
		return Field{}, errValidation("unsupported field type", []map[string]any{
			fieldDiagnostic("type", "unsupported field type: "+string(field.Type)),
		})
	}
	system := existing != nil && existing.System
	if s.registry.IsSystem(field.Type) && !system {
		return Field{}, errReadOnlyField("system fields are created together with the table")
	}
	if field.Required && !s.registry.CanBeRequired(field.Type) {
		return Field{}, errValidation("the field type does not accept required", []map[string]any{
			fieldDiagnostic("required", "required is not supported by the field type"),
		})
	}
	if field.Unique {
		if !s.registry.CanBeUnique(field.Type) {
			return Field{}, errValidation("the field type does not accept unique", []map[string]any{
				fieldDiagnostic("unique", "unique is not supported by the field type"),
			})
		}
		if field.IsPrimary {
			return Field{}, errValidation("the primary field cannot be unique", []map[string]any{
				fieldDiagnostic("unique", "the primary field cannot be unique"),
			})
		}
	}
	if field.IsPrimary && !s.registry.CanBePrimary(field.Type) {
		return Field{}, errTypeMismatch("the primary field only accepts text, number, date, phone or url")
	}
	property, err := s.registry.ValidateProperty(field.Type, field.Property)
	if err != nil {
		return Field{}, fieldTypeValidation(err)
	}
	field.Property = property
	if existing != nil {
		for index := range field.Options {
			if field.Options[index].ID != "" {
				continue
			}
			for _, option := range existing.Options {
				if strings.EqualFold(strings.TrimSpace(option.Name), strings.TrimSpace(field.Options[index].Name)) {
					field.Options[index].ID = option.ID
					break
				}
			}
		}
	}
	if err := s.validateOptions(ctx, table, field.Type, field, allowEmptyOptions); err != nil {
		return Field{}, err
	}
	description, err := normalizeDescription(field.Description)
	if err != nil {
		return Field{}, err
	}
	field.Description = description
	return field, nil
}

// validateOptions validates the select option list, generates missing option
// IDs and rejects options on types that do not take them.
func (s *Service) validateOptions(_ context.Context, table Table, fieldType fieldtype.Type, field Field, allowEmpty bool) error {
	selectType := fieldType == fieldtype.SingleSelect || fieldType == fieldtype.MultiSelect
	if !selectType {
		if len(field.Options) > 0 {
			return errValidation("options are only supported by select fields", []map[string]any{
				fieldDiagnostic("options", "options are only supported by select fields"),
			})
		}
		field.Options = []fieldtype.Option{}
		return nil
	}
	for index := range field.Options {
		field.Options[index].Name = strings.TrimSpace(field.Options[index].Name)
		if field.Options[index].ID == "" {
			field.Options[index].ID = s.ids.New()
		}
	}
	if allowEmpty && len(field.Options) == 0 {
		// A text-to-select conversion creates the options from the stored
		// values, so an empty list is valid until the conversion runs.
		return nil
	}
	if invalid := fieldtype.ValidateOptions(field.Options, s.optionLimit(table.TenantID)); invalid != nil {
		fields := make([]map[string]any, 0, len(invalid.Errors))
		for _, item := range invalid.Errors {
			fields = append(fields, fieldDiagnostic(item.Attribute, item.Reason))
		}
		return errValidation("invalid select options", fields)
	}
	return nil
}

// fieldInputOf renders a validated field as the FieldInput the slice hooks
// inspect, so the update path presents the same shape as the create path.
func fieldInputOf(field Field) FieldInput {
	return FieldInput{
		Name: field.Name, Type: field.Type, Description: field.Description,
		Required: field.Required, Unique: field.Unique, Options: field.Options,
		Property: field.Property,
	}
}

// prepareFieldInput validates a creation input and returns the field to insert.
func (s *Service) prepareFieldInput(ctx context.Context, table Table, in FieldInput, isPrimary bool) (Field, error) {
	field, err := s.validateFieldDefinition(ctx, table, Field{
		Name: in.Name, Type: in.Type, Description: in.Description, Required: in.Required,
		Unique: in.Unique, Options: in.Options, Property: in.Property, IsPrimary: isPrimary,
	}, nil, false)
	if err != nil {
		return Field{}, err
	}
	return field, nil
}

// fieldTypeValidation renders a field type validation error as the canonical
// 422 with per-attribute diagnostics.
func fieldTypeValidation(err error) error {
	var invalid *fieldtype.ValidationError
	if errors.As(err, &invalid) {
		fields := make([]map[string]any, 0, len(invalid.Errors))
		for _, item := range invalid.Errors {
			fields = append(fields, fieldDiagnostic(item.Attribute, item.Reason))
		}
		return errValidation("invalid field property", fields)
	}
	if errors.Is(err, fieldtype.ErrUnknownType) {
		return errValidation("unknown field type", []map[string]any{fieldDiagnostic("type", "unsupported field type")})
	}
	return err
}

// validatePermutation checks that ids is the complete permutation of the
// active fields.
func validatePermutation(active []Field, ids []string) error {
	if len(ids) != len(active) {
		return errValidation("field_ids must list every active field", []map[string]any{
			fieldDiagnostic("field_ids", "the permutation must contain every active field exactly once"),
		})
	}
	known := make(map[string]struct{}, len(active))
	for _, field := range active {
		known[field.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := known[id]; !ok {
			return errValidation("field_ids contains an unknown field", []map[string]any{
				fieldDiagnostic("field_ids", "unknown field id: "+id),
			})
		}
		if _, duplicate := seen[id]; duplicate {
			return errValidation("field_ids contains a duplicate", []map[string]any{
				fieldDiagnostic("field_ids", "duplicate field id: "+id),
			})
		}
		seen[id] = struct{}{}
	}
	return nil
}

func indexOf(values []string, want string) int {
	for index, value := range values {
		if value == want {
			return index
		}
	}
	return -1
}
