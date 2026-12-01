package data

import (
	"context"

	"github.com/bitnp/onp-backend/internal/platform/db"
)

// lockTenantQuota serializes the quota admission of one tenant: the tenant row
// is locked, so the usage count that follows and the insert it permits are one
// critical section. A plain count-then-insert lets two concurrent creations
// read the same usage and both pass the ceiling (F-MDL-003/F-MDL-005).
//
// Every data-model quota check takes this lock before counting, and nothing in
// the slice locks a tenant row after a table row: the one lock order is
// tenant -> table.
func lockTenantQuota(ctx context.Context, q db.Querier, tenantID string) error {
	var id string
	err := q.QueryRow(ctx, "SELECT id FROM tenants WHERE id=$1 FOR UPDATE", tenantID).Scan(&id)
	_, err = db.One("tenant", id, err)
	return err
}
