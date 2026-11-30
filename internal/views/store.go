package views

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// querier is the subset of pgx the store needs: the pool for reads and the
// caller's transaction for every write, so a view change commits or rolls back
// together with the schema change it belongs to.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// rowScanner is satisfied by pgx.Row and pgx.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

const viewColumns = "id, tenant_id, table_id, name, type, visibility, created_by, config::text, " +
	"version, created_at, updated_at, deleted_at"

// viewInsertColumns is the writable column list: the read list projects the
// configuration as text, an insert passes it as a jsonb parameter.
const viewInsertColumns = "id, tenant_id, table_id, name, type, visibility, created_by, config, " +
	"version, created_at, updated_at, deleted_at"

func scanView(row rowScanner) (View, error) {
	var (
		view   View
		config string
	)
	if err := row.Scan(&view.ID, &view.TenantID, &view.TableID, &view.Name, &view.Type,
		&view.Visibility, &view.CreatedBy, &config, &view.Version, &view.CreatedAt,
		&view.UpdatedAt, &view.DeletedAt); err != nil {
		return View{}, err
	}
	if err := json.Unmarshal([]byte(config), &view.Config); err != nil {
		return View{}, err
	}
	view.Config = normalizeConfig(view.Config)
	return view, nil
}

func insertView(ctx context.Context, q querier, view View) error {
	config, err := json.Marshal(view.Config)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, "INSERT INTO views ("+viewInsertColumns+") VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,$9,$10,$11,$12)",
		view.ID, view.TenantID, view.TableID, view.Name, view.Type, view.Visibility,
		view.CreatedBy, string(config), view.Version, view.CreatedAt, view.UpdatedAt, view.DeletedAt)
	return err
}

func updateViewRow(ctx context.Context, q querier, view View) error {
	config, err := json.Marshal(view.Config)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, "UPDATE views SET name=$1, config=$2, version=$3, updated_at=$4 "+
		"WHERE id=$5 AND tenant_id=$6",
		view.Name, string(config), view.Version, view.UpdatedAt, view.ID, view.TenantID)
	return err
}

func softDeleteView(ctx context.Context, q querier, tenantID, viewID string, at time.Time) error {
	_, err := q.Exec(ctx, "UPDATE views SET deleted_at=$1, updated_at=$1 "+
		"WHERE id=$2 AND tenant_id=$3 AND deleted_at IS NULL", at, viewID, tenantID)
	return err
}

// viewByID loads one active view of a tenant. A view of another tenant or a
// soft-deleted view is indistinguishable from a missing one.
func viewByID(ctx context.Context, q querier, tenantID, viewID string) (View, error) {
	return scanView(q.QueryRow(ctx, "SELECT "+viewColumns+" FROM views "+
		"WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL", viewID, tenantID))
}

// viewByIDForUpdate loads one active view and locks the row: two concurrent
// updates of the same view serialize on it.
func viewByIDForUpdate(ctx context.Context, q querier, tenantID, viewID string) (View, error) {
	return scanView(q.QueryRow(ctx, "SELECT "+viewColumns+" FROM views "+
		"WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL FOR UPDATE", viewID, tenantID))
}

// viewsByTable lists the active views of one table in creation order.
func viewsByTable(ctx context.Context, q querier, tenantID, tableID string) ([]View, error) {
	rows, err := q.Query(ctx, "SELECT "+viewColumns+" FROM views "+
		"WHERE tenant_id=$1 AND table_id=$2 AND deleted_at IS NULL ORDER BY created_at, id", tenantID, tableID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]View, 0)
	for rows.Next() {
		view, err := scanView(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, rows.Err()
}

// countActiveViews counts the active views of one table, the unit of the
// limit.view_count key and of the last-view guard.
func countActiveViews(ctx context.Context, q querier, tableID string) (int64, error) {
	var total int64
	err := q.QueryRow(ctx, "SELECT count(*) FROM views WHERE table_id=$1 AND deleted_at IS NULL", tableID).Scan(&total)
	return total, err
}

// viewNameTaken reports whether an active view of the table already uses the
// name, case-insensitively, ignoring the view being updated.
func viewNameTaken(ctx context.Context, q querier, tableID, name, excludeID string) (bool, error) {
	var taken bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM views WHERE table_id=$1 "+
		"AND lower(name)=lower($2) AND deleted_at IS NULL AND id<>$3)", tableID, name, excludeID).Scan(&taken)
	return taken, err
}

const tableColumns = "id, tenant_id, app_id, name, seq, auto_number_seq, record_count, field_count, " +
	"created_at, updated_at, deleted_at"

func scanTable(row rowScanner) (data.Table, error) {
	var table data.Table
	if err := row.Scan(&table.ID, &table.TenantID, &table.AppID, &table.Name, &table.Seq,
		&table.AutoNumberSeq, &table.RecordCount, &table.FieldCount,
		&table.CreatedAt, &table.UpdatedAt, &table.DeletedAt); err != nil {
		return data.Table{}, err
	}
	return table, nil
}

// tableByID loads one active table of a tenant. The view surface reads the
// table row directly so it does not need write-path dependencies; the
// authorization still goes through the single policy layer.
func tableByID(ctx context.Context, q querier, tenantID, tableID string) (data.Table, error) {
	return scanTable(q.QueryRow(ctx, "SELECT "+tableColumns+" FROM tables "+
		"WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL", tableID, tenantID))
}

// lockTable locks the table row of a write. It is the serialization point of
// every view mutation of a table (and of every field change, which locks the
// same row), so the name uniqueness, the view limit and the last-view guard
// cannot race.
func lockTable(ctx context.Context, q querier, tenantID, tableID string) (data.Table, error) {
	return scanTable(q.QueryRow(ctx, "SELECT "+tableColumns+" FROM tables "+
		"WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL FOR UPDATE", tableID, tenantID))
}

const fieldColumns = "id, tenant_id, table_id, name, type, description, \"position\", is_primary, " +
	"required, unique_flag, options::text, property::text, system, created_at, updated_at"

func scanField(row rowScanner) (data.Field, error) {
	var (
		field             data.Field
		options, property string
	)
	if err := row.Scan(&field.ID, &field.TenantID, &field.TableID, &field.Name, &field.Type,
		&field.Description, &field.Position, &field.IsPrimary, &field.Required, &field.Unique,
		&options, &property, &field.System, &field.CreatedAt, &field.UpdatedAt); err != nil {
		return data.Field{}, err
	}
	if err := json.Unmarshal([]byte(options), &field.Options); err != nil {
		return data.Field{}, err
	}
	if field.Options == nil {
		field.Options = []fieldtype.Option{}
	}
	if err := json.Unmarshal([]byte(property), &field.Property); err != nil {
		return data.Field{}, err
	}
	if field.Property == nil {
		field.Property = map[string]any{}
	}
	return field, nil
}

// fieldsByTable lists the active fields of a table in table order.
func fieldsByTable(ctx context.Context, q querier, tableID string) ([]data.Field, error) {
	rows, err := q.Query(ctx, "SELECT "+fieldColumns+" FROM fields "+
		"WHERE table_id=$1 AND deleted_at IS NULL ORDER BY \"position\", id", tableID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]data.Field, 0)
	for rows.Next() {
		field, err := scanField(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, field)
	}
	return out, rows.Err()
}

// uniqueConstraint reports the violated unique index of a database error.
func uniqueConstraint(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return "", false
	}
	if pgErr.Code != "23505" {
		return "", false
	}
	return pgErr.ConstraintName, true
}
