package identity

import (
	"context"
	"errors"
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Tenant{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.store.CreateTenant(ctx, tx, tenant); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "tenants_name_key" {
			return Tenant{}, errs.Conflict("tenant.name_conflict", "tenant name already exists")
		}
		return Tenant{}, errs.Internal(err)
	}
	if err := s.store.CreateUser(ctx, tx, admin); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok {
			switch constraint {
			case "users_username_key":
				return Tenant{}, errs.Conflict("user.username_conflict", "username already exists")
			case "users_email_key":
				return Tenant{}, errs.Conflict("user.email_conflict", "email already exists")
			}
		}
		return Tenant{}, errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: tenant.ID, Action: "tenant.create", ResourceType: "tenant", ResourceID: tenant.ID,
		After: map[string]any{"name": tenant.Name},
	}); err != nil {
		return Tenant{}, err
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: tenant.ID, Action: "user.create", ResourceType: "user", ResourceID: admin.ID,
		After: map[string]any{"username": admin.Username, "email": admin.Email, "scopes": admin.Scopes},
	}); err != nil {
		return Tenant{}, err
	}
	if complete != nil {
		if err := complete(ctx, tx, tenant); err != nil {
			return Tenant{}, errs.Internal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Tenant{}, errs.Internal(err)
	}
	return tenant, nil
}

// ListTenants pages every tenant. Platform administrators only.
func (s *Service) ListTenants(ctx context.Context, actor Actor, limit, offset int) ([]Tenant, int, error) {
	if !actor.IsPlatformAdmin() {
		return nil, 0, errScopeInsufficient()
	}
	items, total, err := s.store.ListTenants(ctx, s.pool, limit, offset)
	if err != nil {
		return nil, 0, errs.Internal(err)
	}
	return items, total, nil
}

// GetTenant authorizes and loads one tenant.
func (s *Service) GetTenant(ctx context.Context, actor Actor, tenantID string) (Tenant, error) {
	if !s.canReadTenant(actor, tenantID) {
		return Tenant{}, errNotFound("tenant")
	}
	tenant, err := s.store.Tenant(ctx, s.pool, tenantID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Tenant{}, errNotFound("tenant")
		}
		return Tenant{}, errs.Internal(err)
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Tenant{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenant, err := s.store.TenantForUpdate(ctx, tx, tenantID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Tenant{}, errNotFound("tenant")
		}
		return Tenant{}, errs.Internal(err)
	}
	before := map[string]any{"name": tenant.Name, "status": tenant.Status}
	if req.Name != nil {
		tenant.Name = strings.TrimSpace(*req.Name)
	}
	if req.Status != nil {
		tenant.Status = *req.Status
	}
	tenant.UpdatedAt = s.clock.Now()
	if err := s.store.UpdateTenant(ctx, tx, tenant); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "tenants_name_key" {
			return Tenant{}, errs.Conflict("tenant.name_conflict", "tenant name already exists")
		}
		return Tenant{}, errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: tenant.ID, Action: "tenant.update", ResourceType: "tenant", ResourceID: tenant.ID,
		Before: before, After: map[string]any{"name": tenant.Name, "status": tenant.Status},
	}); err != nil {
		return Tenant{}, err
	}
	s.publishChange(ctx, tx, tenant.ID)
	if err := tx.Commit(ctx); err != nil {
		return Tenant{}, errs.Internal(err)
	}
	s.invalidateTenant(tenant.ID)
	return tenant, nil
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
