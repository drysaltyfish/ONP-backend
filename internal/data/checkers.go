package data

import (
	"context"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Checkers implements the two seams the authorization slice asks of the data
// model: table-scoped roles may only reference fields of the bound table, and
// bindings may only target apps and tables that exist in the tenant.
type Checkers struct {
	pool *pgxpool.Pool
}

// NewCheckers builds the checker implementation.
func NewCheckers(pool *pgxpool.Pool) *Checkers { return &Checkers{pool: pool} }

var (
	_ policy.FieldChecker    = (*Checkers)(nil)
	_ policy.ResourceChecker = (*Checkers)(nil)
)

// MissingFields returns the field IDs that do not belong to the table.
func (c *Checkers) MissingFields(ctx context.Context, q db.Querier, tenantID, tableID string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, "SELECT id FROM fields WHERE tenant_id=$1 AND table_id=$2 "+
		"AND deleted_at IS NULL AND id = ANY($3)", tenantID, tableID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owned := make(map[string]struct{}, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		owned[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	missing := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := owned[id]; !ok {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// Exists reports whether the binding target exists in the tenant and, for a
// table, belongs to the application.
func (c *Checkers) Exists(ctx context.Context, q db.Querier, tenantID, appID, resourceType, resourceID string) (bool, error) {
	var exists bool
	switch resourceType {
	case "app":
		err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM apps WHERE id=$1 AND tenant_id=$2 AND deleted_at IS NULL)",
			resourceID, tenantID).Scan(&exists)
		return exists, err
	case "table":
		err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM tables WHERE id=$1 AND app_id=$2 "+
			"AND tenant_id=$3 AND deleted_at IS NULL)", resourceID, appID, tenantID).Scan(&exists)
		return exists, err
	default:
		// resource_type is caller input, so an unknown one is a client error:
		// a 500 would blame the server for a request it can name, and the next
		// binding level added to policy would turn into an outage instead of a
		// rejected request.
		return false, unsupportedResourceType(resourceType)
	}
}

// unsupportedResourceType is the client error of a binding target this checker
// cannot resolve, shaped like the policy slice's answer (validation.invalid
// with details.fields, D12).
func unsupportedResourceType(resourceType string) error {
	e := errs.New("validation.unsupported_resource_type", http.StatusUnprocessableEntity,
		"bindings only support app and table resources")
	e.Details = map[string]any{"fields": []map[string]any{
		errs.FieldError("resource_type", "unsupported resource type: "+resourceType),
	}}
	return e
}

// AppLister is the seam /auth/me consumes: the accessible applications of a
// user. It matches identity.AppLister, which returns the app payloads as-is.
type AppLister interface {
	AppsForUser(ctx context.Context, tenantID, userID string) ([]any, error)
}

var _ AppLister = (*Service)(nil)
