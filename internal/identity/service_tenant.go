package identity

import (
	"context"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

// CreateTenant creates a tenant and its initial administrator atomically. When
// complete is non-nil it runs inside the same transaction, which is how the
// idempotency record is committed together with the write.
func (s *Service) CreateTenant(ctx context.Context, actor Actor, req CreateTenantRequest, complete func(context.Context, pgx.Tx, Tenant) error) (Tenant, error) {
	if !actor.IsPlatformAdmin() {
		return Tenant{}, errScopeInsufficient()
	}
	if err := ValidateTenantName(req.Name); err != nil {
		return Tenant{}, err
	}
	if err := ValidateUsername(req.AdminUsername); err != nil {
		return Tenant{}, err
	}
	name := NormalizeUsername(req.AdminUsername)
	email := NormalizeEmail(req.AdminEmail)
	if email != "" {
		if err := ValidateEmail(email); err != nil {
			return Tenant{}, err
		}
	}
	if err := ValidatePassword(req.AdminPassword); err != nil {
		return Tenant{}, err
	}
	hash, err := s.hasher.Hash(req.AdminPassword)
	if err != nil {
		return Tenant{}, errs.Internal(err)
	}
	now := s.clock.Now()
	tenant := Tenant{
		ID: s.ids.New(), Name: strings.TrimSpace(req.Name), Status: TenantActive,
		CreatedAt: now, UpdatedAt: now,
	}
	admin := User{
		ID: s.ids.New(), TenantID: &tenant.ID, Username: name, Email: email, Status: UserActive,
		PasswordHash: hash, Scopes: []string{ScopeTenantAdmin}, CreatedAt: now, UpdatedAt: now,
	}
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := s.store.CreateTenant(ctx, tx, tenant); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "tenants_name_key" {
				return errs.Conflict("tenant.name_conflict", "tenant name already exists")
			}
			return err
		}
		if err := s.store.CreateUser(ctx, tx, admin); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok {
				switch constraint {
				case "users_username_key":
					return errs.Conflict("user.username_conflict", "username already exists")
				case "users_email_key":
					return errs.Conflict("user.email_conflict", "email already exists")
				}
			}
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: tenant.ID, Action: "tenant.create", ResourceType: "tenant", ResourceID: tenant.ID,
			After: map[string]any{"name": tenant.Name},
		}); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: tenant.ID, Action: "user.create", ResourceType: "user", ResourceID: admin.ID,
			After: map[string]any{"username": admin.Username, "email": admin.Email, "scopes": admin.Scopes},
		}); err != nil {
			return err
		}
		if complete != nil {
			if err := complete(ctx, tx, tenant); err != nil {
				return err
			}
		}
		return nil
	})
	tenant, err = db.One("tenant", tenant, txErr)
	if err != nil {
		return Tenant{}, err
	}
	return tenant, nil
}

// ListTenants pages every tenant. Platform administrators only.
func (s *Service) ListTenants(ctx context.Context, actor Actor, limit, offset int) ([]Tenant, int, error) {
	if !actor.IsPlatformAdmin() {
		return nil, 0, errScopeInsufficient()
	}
	items, total, listErr := s.store.ListTenants(ctx, s.pool, limit, offset)
	items, listErr = db.One("tenant", items, listErr)
	if listErr != nil {
		return nil, 0, listErr
	}
	return items, total, nil
}

// GetTenant authorizes and loads one tenant.
func (s *Service) GetTenant(ctx context.Context, actor Actor, tenantID string) (Tenant, error) {
	if !s.canReadTenant(actor, tenantID) {
		return Tenant{}, errNotFound("tenant")
	}
	loaded, loadErr := s.store.Tenant(ctx, s.pool, tenantID)
	tenant, err := db.One("tenant", loaded, loadErr)
	if err != nil {
		return Tenant{}, err
	}
	return tenant, nil
}

// UpdateTenant changes name, status or (not yet) limit overrides.
func (s *Service) UpdateTenant(ctx context.Context, actor Actor, tenantID string, req PatchTenantRequest) (Tenant, error) {
	if !s.canReadTenant(actor, tenantID) {
		return Tenant{}, errNotFound("tenant")
	}
	if !actor.IsPlatformAdmin() && !(actor.TenantID == tenantID && actor.IsTenantAdmin()) {
		return Tenant{}, errScopeInsufficient()
	}
	if req.Status != nil && !actor.IsPlatformAdmin() {
		return Tenant{}, errScopeInsufficient()
	}
	if len(req.Limits) > 0 {
		if s.limits == nil {
			return Tenant{}, errs.New("validation.limits_not_supported", 422, "tenant limit overrides are not supported yet")
		}
		if err := s.limits.SetTenantLimits(ctx, actor, tenantID, req.Limits); err != nil {
			return Tenant{}, err
		}
	}
	if req.Name != nil {
		if err := ValidateTenantName(*req.Name); err != nil {
			return Tenant{}, err
		}
	}
	if req.Status != nil && !validStatus(*req.Status, TenantActive, TenantSuspended) {
		return Tenant{}, fieldInvalid("status", "status must be active or suspended")
	}
	var tenant Tenant
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := s.store.TenantForUpdate(ctx, tx, tenantID)
		loaded, err := db.One("tenant", row, rowErr)
		if err != nil {
			return err
		}
		before := map[string]any{"name": loaded.Name, "status": loaded.Status}
		if req.Name != nil {
			loaded.Name = strings.TrimSpace(*req.Name)
		}
		if req.Status != nil {
			loaded.Status = *req.Status
		}
		loaded.UpdatedAt = s.clock.Now()
		if err := s.store.UpdateTenant(ctx, tx, loaded); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "tenants_name_key" {
				return errs.Conflict("tenant.name_conflict", "tenant name already exists")
			}
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: loaded.ID, Action: "tenant.update", ResourceType: "tenant", ResourceID: loaded.ID,
			Before: before, After: map[string]any{"name": loaded.Name, "status": loaded.Status},
		}); err != nil {
			return err
		}
		s.publishChange(ctx, tx, loaded.ID)
		tenant = loaded
		return nil
	})
	updated, updatedErr := db.One("tenant", tenant, txErr)
	if updatedErr != nil {
		return Tenant{}, updatedErr
	}
	s.invalidateTenant(updated.ID)
	return updated, nil
}

func (s *Service) canReadTenant(actor Actor, tenantID string) bool {
	if actor.IsPlatformAdmin() {
		return true
	}
	if actor.TenantID == "" {
		return false
	}
	if actor.TenantID != tenantID {
		return false
	}
	return actor.IsTenantAdmin()
}
