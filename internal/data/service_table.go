package data

import (
	"context"
	"errors"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
)

// fieldSpec is one field created together with a table: the primary field, a
// system field or a client-supplied initial field.
type fieldSpec struct {
	Input   FieldInput
	Primary bool
	System  bool
}

// CreateTable creates a data table with its primary field, the four system
// fields and the optional initial fields (F-MDL-003).
func (s *Service) CreateTable(ctx context.Context, appID string, in TableInput) (Table, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return Table{}, err
	}
	app, err := appByID(ctx, s.pool, sub.TenantID, appID, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Table{}, errNotFound("app")
		}
		return Table{}, errs.Internal(err)
	}
	if err := s.requireAny(ctx, sub, appResource(app), policy.PermTableCreate, policy.PermTableManage); err != nil {
		return Table{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Table{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	table, _, err := s.createTableTx(ctx, tx, app, in, true)
	if err != nil {
		return Table{}, err
	}
	if err := s.completeIdempotency(ctx, tx, 201, table); err != nil {
		return Table{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Table{}, errs.Internal(err)
	}
	return table, nil
}

// createTableTx is the reused table-creation entry point: application creation
// calls it for the default table and the REST handler calls it for explicit
// tables. Later slices observe it through Hooks.TableCreated.
func (s *Service) createTableTx(ctx context.Context, tx pgx.Tx, app App, in TableInput, audit bool) (Table, []Field, error) {
	name, err := normalizeName(in.Name)
	if err != nil {
		return Table{}, nil, err
	}
	if s.limits() != nil {
		current, err := countActiveTables(ctx, tx, app.TenantID)
		if err != nil {
			return Table{}, nil, errs.Internal(err)
		}
		if err := s.limits().CheckAdd(app.TenantID, configsvc.KindTables, current, 1); err != nil {
			return Table{}, nil, err
		}
	}
	now := s.now()
	table := Table{
		ID: s.ids.New(), TenantID: app.TenantID, AppID: app.ID, Name: name,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := insertTable(ctx, tx, table); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "tables_app_name_key" {
			return Table{}, nil, errTableNameConflict()
		}
		return Table{}, nil, errs.Internal(err)
	}

	specs := make([]fieldSpec, 0, 5+len(in.Fields))
	specs = append(specs, fieldSpec{Input: FieldInput{Name: PrimaryFieldName, Type: fieldtype.Text}, Primary: true})
	for _, system := range systemFieldNames {
		specs = append(specs, fieldSpec{Input: FieldInput{Name: system.Name, Type: system.Type}, System: true})
	}
	for _, input := range in.Fields {
		if err := s.hooks.validateField(ctx, tx, table, input); err != nil {
			return Table{}, nil, err
		}
		specs = append(specs, fieldSpec{Input: input})
	}

	fields := make([]Field, 0, len(specs))
	userFields := 0
	for index, spec := range specs {
		field, err := s.createFieldTx(ctx, tx, table, spec, index)
		if err != nil {
			return Table{}, nil, err
		}
		if !field.System && !spec.Primary {
			userFields++
		}
		if spec.Primary {
			userFields++
		}
		fields = append(fields, field)
	}
	table.FieldCount = userFields
	if _, err := tx.Exec(ctx, "UPDATE tables SET field_count=$1 WHERE id=$2", userFields, table.ID); err != nil {
		return Table{}, nil, errs.Internal(err)
	}
	if err := s.hooks.tableCreated(ctx, tx, table, fields); err != nil {
		return Table{}, nil, err
	}
	if audit {
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: table.TenantID, Action: "table.create", ResourceType: "table", ResourceID: table.ID,
			After: map[string]any{"app_id": app.ID, "name": table.Name},
		}); err != nil {
			return Table{}, nil, err
		}
		for _, field := range fields {
			if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
				TenantID: table.TenantID, Action: "field.create", ResourceType: "field", ResourceID: field.ID,
				After: map[string]any{"table_id": table.ID, "name": field.Name, "type": string(field.Type)},
			}); err != nil {
				return Table{}, nil, err
			}
		}
	}
	return table, fields, nil
}

// createFieldTx inserts one field and its expression index at the given
// position.
func (s *Service) createFieldTx(ctx context.Context, tx pgx.Tx, table Table, spec fieldSpec, position int) (Field, error) {
	now := s.now()
	field := Field{
		ID: s.ids.New(), TenantID: table.TenantID, TableID: table.ID,
		Position: position, IsPrimary: spec.Primary, System: spec.System,
		CreatedAt: now, UpdatedAt: now,
	}
	if spec.System {
		field.Name = spec.Input.Name
		field.Type = spec.Input.Type
		field.Property = s.registry.DefaultProperty(field.Type)
		field.Options = []fieldtype.Option{}
	} else {
		prepared, err := s.prepareFieldInput(ctx, table, spec.Input, spec.Primary)
		if err != nil {
			return Field{}, err
		}
		field.Name = prepared.Name
		field.Type = prepared.Type
		field.Description = prepared.Description
		field.Required = prepared.Required
		field.Unique = prepared.Unique
		field.Options = prepared.Options
		field.Property = prepared.Property
	}
	if err := insertField(ctx, tx, field); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok {
			switch constraint {
			case "fields_table_name_key":
				return Field{}, errFieldNameConflict()
			case "fields_primary_key":
				return Field{}, errIndexLocked("a table already has a primary field")
			}
		}
		return Field{}, errs.Internal(err)
	}
	if err := ensureFieldIndex(ctx, tx, field); err != nil {
		return Field{}, errs.Internal(err)
	}
	return field, nil
}

// ListTables lists the active tables of an application the caller may read.
func (s *Service) ListTables(ctx context.Context, appID string) ([]Table, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return nil, err
	}
	app, err := appByID(ctx, s.pool, sub.TenantID, appID, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound("app")
		}
		return nil, errs.Internal(err)
	}
	if err := s.require(ctx, sub, appResource(app), policy.PermAppRead); err != nil {
		return nil, err
	}
	tables, err := tablesByApp(ctx, s.pool, sub.TenantID, appID)
	if err != nil {
		return nil, errs.Internal(err)
	}
	if tables == nil {
		tables = []Table{}
	}
	return tables, nil
}

// GetTable loads one active table the caller may read.
func (s *Service) GetTable(ctx context.Context, tableID string) (Table, error) {
	_, table, err := s.tableForRead(ctx, tableID)
	return table, err
}

// UpdateTable renames a data table.
func (s *Service) UpdateTable(ctx context.Context, tableID string, patch TablePatch) (Table, error) {
	sub, _, err := s.tableForManage(ctx, tableID)
	if err != nil {
		return Table{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Table{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	locked, err := tableForUpdate(ctx, tx, sub.TenantID, tableID, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Table{}, errNotFound("table")
		}
		return Table{}, errs.Internal(err)
	}
	before := map[string]any{"name": locked.Name}
	if name, ok := patch.Name.Get(); ok {
		normalized, err := normalizeName(name)
		if err != nil {
			return Table{}, err
		}
		locked.Name = normalized
	}
	locked.UpdatedAt = s.now()
	if err := updateTable(ctx, tx, locked); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "tables_app_name_key" {
			return Table{}, errTableNameConflict()
		}
		return Table{}, errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "table.update", ResourceType: "table", ResourceID: locked.ID,
		Before: before, After: map[string]any{"name": locked.Name},
	}); err != nil {
		return Table{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Table{}, errs.Internal(err)
	}
	return locked, nil
}

// DeleteTable soft deletes a table. Records, fields and operations stay; only
// the table becomes inaccessible (F-MDL-004).
func (s *Service) DeleteTable(ctx context.Context, tableID string) error {
	sub, table, err := s.tableForManage(ctx, tableID)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	now := s.now()
	if err := softDeleteTable(ctx, tx, sub.TenantID, tableID, now); err != nil {
		return errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "table.delete", ResourceType: "table", ResourceID: tableID,
		Before: map[string]any{"name": table.Name},
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return errs.Internal(err)
	}
	return nil
}

// RestoreTable restores a table deleted within the restore window. Fields,
// records, seq and counters come back unchanged.
func (s *Service) RestoreTable(ctx context.Context, tableID string) (Table, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return Table{}, err
	}
	table, err := tableByID(ctx, s.pool, sub.TenantID, tableID, true)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Table{}, errNotFound("table")
		}
		return Table{}, errs.Internal(err)
	}
	if _, err := appByID(ctx, s.pool, sub.TenantID, table.AppID, false); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Table{}, errNotFound("table")
		}
		return Table{}, errs.Internal(err)
	}
	if table.DeletedAt == nil {
		return table, nil
	}
	if table.DeletedAt.Before(s.restoreDeadline()) {
		return Table{}, errNotFound("table")
	}
	if err := s.require(ctx, sub, tableResource(table), policy.PermTableManage); err != nil {
		return Table{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Table{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tableForUpdate(ctx, tx, sub.TenantID, tableID, true); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Table{}, errNotFound("table")
		}
		return Table{}, errs.Internal(err)
	}
	if s.limits() != nil {
		current, err := countActiveTables(ctx, tx, sub.TenantID)
		if err != nil {
			return Table{}, errs.Internal(err)
		}
		if err := s.limits().CheckAdd(sub.TenantID, configsvc.KindTables, current, 1); err != nil {
			return Table{}, err
		}
	}
	now := s.now()
	if err := restoreTableRow(ctx, tx, sub.TenantID, tableID, now); err != nil {
		return Table{}, errs.Internal(err)
	}
	table.DeletedAt = nil
	table.UpdatedAt = now
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "table.restore", ResourceType: "table", ResourceID: tableID,
		After: map[string]any{"name": table.Name},
	}); err != nil {
		return Table{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Table{}, errs.Internal(err)
	}
	return table, nil
}

// tableForRead loads an active table whose parent app is active and
// authorizes table:read.
func (s *Service) tableForRead(ctx context.Context, tableID string) (policy.Subject, Table, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return policy.Subject{}, Table{}, err
	}
	table, err := s.activeTable(ctx, s.pool, sub.TenantID, tableID)
	if err != nil {
		return policy.Subject{}, Table{}, err
	}
	if err := s.require(ctx, sub, tableResource(table), policy.PermTableRead); err != nil {
		return policy.Subject{}, Table{}, err
	}
	return sub, table, nil
}

// tableForManage loads an active table and authorizes table:manage.
func (s *Service) tableForManage(ctx context.Context, tableID string) (policy.Subject, Table, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return policy.Subject{}, Table{}, err
	}
	table, err := s.activeTable(ctx, s.pool, sub.TenantID, tableID)
	if err != nil {
		return policy.Subject{}, Table{}, err
	}
	if err := s.require(ctx, sub, tableResource(table), policy.PermTableManage); err != nil {
		return policy.Subject{}, Table{}, err
	}
	return sub, table, nil
}

// activeTable loads a table that is not deleted and whose application is not
// deleted: a table of a deleted app is inaccessible.
func (s *Service) activeTable(ctx context.Context, q db.Querier, tenantID, tableID string) (Table, error) {
	table, err := tableByID(ctx, q, tenantID, tableID, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Table{}, errNotFound("table")
		}
		return Table{}, errs.Internal(err)
	}
	if _, err := appByID(ctx, q, tenantID, table.AppID, false); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Table{}, errNotFound("table")
		}
		return Table{}, errs.Internal(err)
	}
	return table, nil
}

// requireAny allows the operation when any permission is granted.
func (s *Service) requireAny(ctx context.Context, sub policy.Subject, res policy.Resource, perms ...policy.Permission) error {
	var denial policy.Decision
	for _, perm := range perms {
		decision, err := s.policy.Decide(ctx, sub, res, perm)
		if err != nil {
			return err
		}
		if decision.Allowed {
			return nil
		}
		if denial.Code == "" {
			denial = decision
		}
	}
	return policy.ErrorFor(denial)
}
