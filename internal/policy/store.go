package policy

import (
	"context"
	"encoding/json"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FieldChecker verifies that field IDs belong to a table. The data-model slice
// (ticket 06) injects the production implementation; while it is nil,
// table-scoped roles accept any field ID and the query layer stays responsible
// for field existence.
type FieldChecker interface {
	MissingFields(ctx context.Context, q db.Querier, tenantID, tableID string, fieldIDs []string) ([]string, error)
}

// ResourceChecker verifies that a binding target exists inside a tenant and
// app. Ticket 06 injects the implementation once apps and tables exist; nil
// accepts any non-empty identifier because M1 has no apps or tables table yet.
type ResourceChecker interface {
	Exists(ctx context.Context, q db.Querier, tenantID, appID, resourceType, resourceID string) (bool, error)
}

// Store owns every SQL statement of the authorization domain.
type Store struct{ pool *pgxpool.Pool }

// NewStore wraps a connection pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const roleColumns = "id, tenant_id, app_id, name, system, permissions::text, " +
	"COALESCE(row_predicate::text,''), COALESCE(field_perms::text,''), created_at, updated_at"

const bindingColumns = "id, tenant_id, app_id, role_id, principal_type, principal_id, resource_type, resource_id, created_at"

type rowScanner interface{ Scan(dest ...any) error }

func scanRole(row rowScanner) (Role, error) {
	var (
		r                        Role
		perms, predicate, fields string
	)
	if err := row.Scan(&r.ID, &r.TenantID, &r.AppID, &r.Name, &r.System, &perms, &predicate, &fields, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return Role{}, err
	}
	if err := json.Unmarshal([]byte(perms), &r.Permissions); err != nil {
		return Role{}, err
	}
	if r.Permissions == nil {
		r.Permissions = Permissions{}
	}
	if predicate != "" {
		if err := json.Unmarshal([]byte(predicate), &r.RowPredicate); err != nil {
			return Role{}, err
		}
	}
	if fields != "" {
		if err := json.Unmarshal([]byte(fields), &r.FieldPerms); err != nil {
			return Role{}, err
		}
	}
	return r, nil
}

func scanBinding(row rowScanner) (RoleBinding, error) {
	var b RoleBinding
	if err := row.Scan(&b.ID, &b.TenantID, &b.AppID, &b.RoleID, &b.PrincipalType, &b.PrincipalID, &b.ResourceType, &b.ResourceID, &b.CreatedAt); err != nil {
		return RoleBinding{}, err
	}
	return b, nil
}

func predicateArg(p map[string]any) any {
	if len(p) == 0 {
		return nil
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil
	}
	return string(raw)
}

func fieldPermsArg(p FieldPerms) any {
	if len(p) == 0 {
		return nil
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil
	}
	return string(raw)
}

// --- roles ---

// CreateRole inserts one role.
func (s *Store) CreateRole(ctx context.Context, q db.Querier, r Role) error {
	perms, err := json.Marshal(r.Permissions)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, "INSERT INTO roles "+
		"(id, tenant_id, app_id, name, system, permissions, row_predicate, field_perms, created_at, updated_at) "+
		"VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)",
		r.ID, r.TenantID, r.AppID, r.Name, r.System, string(perms),
		predicateArg(r.RowPredicate), fieldPermsArg(r.FieldPerms), r.CreatedAt, r.UpdatedAt)
	return err
}

// Role loads one role inside a tenant and app.
func (s *Store) Role(ctx context.Context, q db.Querier, tenantID, appID, roleID string) (Role, error) {
	return scanRole(q.QueryRow(ctx, "SELECT "+roleColumns+
		" FROM roles WHERE id=$1 AND tenant_id=$2 AND app_id=$3", roleID, tenantID, appID))
}

// RoleForUpdate locks one role row.
func (s *Store) RoleForUpdate(ctx context.Context, q db.Querier, tenantID, appID, roleID string) (Role, error) {
	return scanRole(q.QueryRow(ctx, "SELECT "+roleColumns+
		" FROM roles WHERE id=$1 AND tenant_id=$2 AND app_id=$3 FOR UPDATE", roleID, tenantID, appID))
}

// RoleByName loads a role by its display name (case-insensitive).
func (s *Store) RoleByName(ctx context.Context, q db.Querier, tenantID, appID, name string) (Role, error) {
	return scanRole(q.QueryRow(ctx, "SELECT "+roleColumns+
		" FROM roles WHERE tenant_id=$1 AND app_id=$2 AND lower(name)=lower($3)", tenantID, appID, name))
}

// Roles lists every role of one app ordered by creation.
func (s *Store) Roles(ctx context.Context, q db.Querier, tenantID, appID string) ([]Role, error) {
	rows, err := q.Query(ctx, "SELECT "+roleColumns+
		" FROM roles WHERE tenant_id=$1 AND app_id=$2 ORDER BY created_at, id", tenantID, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, func(row pgx.Rows) (Role, error) {
		return scanRole(row)
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = make([]Role, 0, 8)
	}
	return out, nil
}

// UpdateRole writes the mutable role fields.
func (s *Store) UpdateRole(ctx context.Context, q db.Querier, r Role) error {
	perms, err := json.Marshal(r.Permissions)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx, "UPDATE roles SET name=$4, permissions=$5, row_predicate=$6, field_perms=$7, updated_at=$8 "+
		"WHERE id=$1 AND tenant_id=$2 AND app_id=$3",
		r.ID, r.TenantID, r.AppID, r.Name, string(perms),
		predicateArg(r.RowPredicate), fieldPermsArg(r.FieldPerms), r.UpdatedAt)
	return err
}

// DeleteRole removes one role and reports whether a row was deleted.
func (s *Store) DeleteRole(ctx context.Context, q db.Querier, tenantID, appID, roleID string) (int64, error) {
	tag, err := q.Exec(ctx, "DELETE FROM roles WHERE id=$1 AND tenant_id=$2 AND app_id=$3", roleID, tenantID, appID)
	return tag.RowsAffected(), err
}

// CountRoleBindings counts the bindings that still reference a role.
func (s *Store) CountRoleBindings(ctx context.Context, q db.Querier, roleID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, "SELECT count(*) FROM role_bindings WHERE role_id=$1", roleID).Scan(&n)
	return n, err
}

// --- bindings ---

// InsertBinding inserts one binding and reports whether it was newly created.
// The unique index makes repeated bindings idempotent.
func (s *Store) InsertBinding(ctx context.Context, q db.Querier, b RoleBinding) (bool, error) {
	tag, err := q.Exec(ctx, "INSERT INTO role_bindings "+
		"("+bindingColumns+") VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) "+
		"ON CONFLICT (role_id, principal_type, principal_id, resource_type, resource_id) DO NOTHING",
		b.ID, b.TenantID, b.AppID, b.RoleID, b.PrincipalType, b.PrincipalID, b.ResourceType, b.ResourceID, b.CreatedAt)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// Binding loads one binding inside a tenant and app.
func (s *Store) Binding(ctx context.Context, q db.Querier, tenantID, appID, bindingID string) (RoleBinding, error) {
	return scanBinding(q.QueryRow(ctx, "SELECT "+bindingColumns+
		" FROM role_bindings WHERE id=$1 AND tenant_id=$2 AND app_id=$3", bindingID, tenantID, appID))
}

// BindingByUnique loads a binding by its natural key.
func (s *Store) BindingByUnique(ctx context.Context, q db.Querier, b RoleBinding) (RoleBinding, error) {
	return scanBinding(q.QueryRow(ctx, "SELECT "+bindingColumns+
		" FROM role_bindings WHERE role_id=$1 AND principal_type=$2 AND principal_id=$3 "+
		"AND resource_type=$4 AND resource_id=$5",
		b.RoleID, b.PrincipalType, b.PrincipalID, b.ResourceType, b.ResourceID))
}

// Bindings lists the bindings of one app ordered by creation.
func (s *Store) Bindings(ctx context.Context, q db.Querier, tenantID, appID string) ([]RoleBinding, error) {
	rows, err := q.Query(ctx, "SELECT "+bindingColumns+
		" FROM role_bindings WHERE tenant_id=$1 AND app_id=$2 ORDER BY created_at, id", tenantID, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, func(row pgx.Rows) (RoleBinding, error) {
		return scanBinding(row)
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = make([]RoleBinding, 0, 8)
	}
	return out, nil
}

// DeleteBinding removes one binding and reports whether a row was deleted.
func (s *Store) DeleteBinding(ctx context.Context, q db.Querier, tenantID, appID, bindingID string) (int64, error) {
	tag, err := q.Exec(ctx, "DELETE FROM role_bindings WHERE id=$1 AND tenant_id=$2 AND app_id=$3",
		bindingID, tenantID, appID)
	return tag.RowsAffected(), err
}

// CountPrincipalBindings counts every binding held by a user or group. The
// identity slice uses it to refuse deleting a group that still grants access.
func (s *Store) CountPrincipalBindings(ctx context.Context, q db.Querier, tenantID string, principalType PrincipalType, principalID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, "SELECT count(*) FROM role_bindings WHERE tenant_id=$1 AND principal_type=$2 AND principal_id=$3",
		tenantID, principalType, principalID).Scan(&n)
	return n, err
}

// AppExists reports whether an application belongs to the tenant and is not
// soft-deleted. It backs the ownership check of the management write surface:
// roles.app_id and role_bindings.app_id are plain text columns without a
// foreign key, so nothing in the schema ties a row to an application of the
// same tenant.
func (s *Store) AppExists(ctx context.Context, q db.Querier, tenantID, appID string) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM apps "+
		"WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL)", appID, tenantID).Scan(&exists)
	return exists, err
}

// --- principals ---

// UserExists reports whether a user belongs to the tenant.
func (s *Store) UserExists(ctx context.Context, q db.Querier, tenantID, userID string) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND tenant_id=$2)", userID, tenantID).Scan(&exists)
	return exists, err
}

// GroupExists reports whether a group belongs to the tenant.
func (s *Store) GroupExists(ctx context.Context, q db.Querier, tenantID, groupID string) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM groups WHERE id=$1 AND tenant_id=$2)", groupID, tenantID).Scan(&exists)
	return exists, err
}

// ViewExists reports whether a view belongs to the tenant and lives in the
// given application. It is the binding-target check of the view level: a view
// of another tenant or of another app is indistinguishable from a missing one.
func (s *Store) ViewExists(ctx context.Context, q db.Querier, tenantID, appID, viewID string) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM views v "+
		"JOIN tables t ON t.id = v.table_id AND t.tenant_id = v.tenant_id "+
		"WHERE v.id=$1 AND v.tenant_id=$2 AND t.app_id=$3 "+
		"AND v.deleted_at IS NULL AND t.deleted_at IS NULL)",
		viewID, tenantID, appID).Scan(&exists)
	return exists, err
}

// GroupIDs lists the groups a user belongs to inside a tenant.
func (s *Store) GroupIDs(ctx context.Context, q db.Querier, tenantID, userID string) ([]string, error) {
	rows, err := q.Query(ctx, "SELECT group_id FROM group_members WHERE tenant_id=$1 AND user_id=$2 ORDER BY group_id",
		tenantID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, func(row pgx.Rows) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = make([]string, 0, 4)
	}
	return out, nil
}

// --- grants ---

// Grants loads every grant that can affect the given subject on one app and
// (optionally) one table and one view. A single round trip resolves the
// subject's groups, the bindings and the roles. The view level is the narrowest
// one: it only contributes the grants of that exact view.
func (s *Store) Grants(ctx context.Context, q db.Querier, tenantID, appID, tableID, viewID, userID string, groupIDs []string) ([]Grant, error) {
	if groupIDs == nil {
		groupIDs = []string{}
	}
	rows, err := q.Query(ctx, "SELECT b.id, b.principal_type, b.principal_id, b.resource_type, b.resource_id, "+
		"r.id, r.name, r.system, r.permissions::text, COALESCE(r.row_predicate::text,''), COALESCE(r.field_perms::text,'') "+
		"FROM role_bindings b JOIN roles r ON r.id = b.role_id AND r.tenant_id = b.tenant_id "+
		"WHERE b.tenant_id=$1 AND b.app_id=$2 AND r.app_id=$2 "+
		"AND ((b.resource_type='app' AND b.resource_id=$2) "+
		"OR (b.resource_type='table' AND $3 <> '' AND b.resource_id=$3) "+
		"OR (b.resource_type='view' AND $4 <> '' AND b.resource_id=$4)) "+
		"AND ((b.principal_type='user' AND b.principal_id=$5) "+
		"OR (b.principal_type='group' AND b.principal_id = ANY($6::text[]))) "+
		"ORDER BY b.id",
		tenantID, appID, tableID, viewID, userID, groupIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, scanGrant)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = make([]Grant, 0, 8)
	}
	return out, nil
}

// scanGrant decodes one grant row of the bindings-and-roles join.
func scanGrant(row pgx.Rows) (Grant, error) {
	var (
		g                        Grant
		perms, predicate, fields string
	)
	if err := row.Scan(&g.BindingID, &g.PrincipalType, &g.PrincipalID, &g.BindingResource,
		&g.BindingResourceID, &g.RoleID, &g.RoleName, &g.System, &perms, &predicate, &fields); err != nil {
		return Grant{}, err
	}
	if err := json.Unmarshal([]byte(perms), &g.Permissions); err != nil {
		return Grant{}, err
	}
	if predicate != "" {
		if err := json.Unmarshal([]byte(predicate), &g.RowPredicate); err != nil {
			return Grant{}, err
		}
	}
	if fields != "" {
		if err := json.Unmarshal([]byte(fields), &g.FieldPerms); err != nil {
			return Grant{}, err
		}
	}
	return g, nil
}

// AppIDs lists the apps in which the subject holds at least one binding.
func (s *Store) AppIDs(ctx context.Context, q db.Querier, tenantID, userID string, groupIDs []string) ([]string, error) {
	if groupIDs == nil {
		groupIDs = []string{}
	}
	rows, err := q.Query(ctx, "SELECT DISTINCT b.app_id FROM role_bindings b "+
		"JOIN roles r ON r.id = b.role_id AND r.tenant_id = b.tenant_id "+
		"WHERE b.tenant_id=$1 AND ((b.principal_type='user' AND b.principal_id=$2) "+
		"OR (b.principal_type='group' AND b.principal_id = ANY($3::text[]))) "+
		"ORDER BY b.app_id LIMIT 100",
		tenantID, userID, groupIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, err := db.Collect(rows, func(row pgx.Rows) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = make([]string, 0, 8)
	}
	return out, nil
}

// --- helpers ---
