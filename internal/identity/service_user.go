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

// CreateUser creates a tenant member with an initial password.
func (s *Service) CreateUser(ctx context.Context, actor Actor, req CreateUserRequest) (User, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return User{}, err
	}
	if err := ValidateUsername(req.Username); err != nil {
		return User{}, err
	}
	email := NormalizeEmail(req.Email)
	if err := ValidateEmail(email); err != nil {
		return User{}, err
	}
	if err := ValidatePassword(req.Password); err != nil {
		return User{}, err
	}
	hash, err := s.hasher.Hash(req.Password)
	if err != nil {
		return User{}, errs.Internal(err)
	}
	groupIDs := dedupe(req.GroupIDs)
	now := s.clock.Now()
	tenantID := actor.TenantID
	user := User{
		ID: s.ids.New(), TenantID: &tenantID, Username: NormalizeUsername(req.Username),
		Email: email, Status: UserActive, PasswordHash: hash, Scopes: []string{ScopeMember},
		CreatedAt: now, UpdatedAt: now,
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return User{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.requireGroupsInTenant(ctx, tx, tenantID, groupIDs); err != nil {
		return User{}, err
	}
	if err := s.store.CreateUser(ctx, tx, user); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok {
			switch constraint {
			case "users_username_key":
				return User{}, errs.Conflict("user.username_conflict", "username already exists")
			case "users_email_key":
				return User{}, errs.Conflict("user.email_conflict", "email already exists")
			}
		}
		return User{}, errs.Internal(err)
	}
	if err := s.store.ReplaceUserGroups(ctx, tx, user.ID, tenantID, groupIDs, now); err != nil {
		return User{}, errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: tenantID, Action: "user.create", ResourceType: "user", ResourceID: user.ID,
		After: map[string]any{"username": user.Username, "email": user.Email, "scopes": user.Scopes},
	}); err != nil {
		return User{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, errs.Internal(err)
	}
	return user, nil
}

// ListUsers pages the caller's tenant users.
func (s *Service) ListUsers(ctx context.Context, actor Actor, limit, offset int) ([]User, int, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return nil, 0, err
	}
	items, total, err := s.store.ListUsers(ctx, s.pool, actor.TenantID, limit, offset)
	if err != nil {
		return nil, 0, errs.Internal(err)
	}
	return items, total, nil
}

// GetUser loads one user inside the caller's tenant; other tenants are 404.
func (s *Service) GetUser(ctx context.Context, actor Actor, userID string) (User, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return User{}, err
	}
	user, err := s.store.User(ctx, s.pool, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return User{}, errNotFound("user")
		}
		return User{}, errs.Internal(err)
	}
	if derefString(user.TenantID) != actor.TenantID {
		return User{}, errNotFound("user")
	}
	return user, nil
}

// UpdateUser changes email, status, scopes and group membership. Status or
// scope changes bump auth_epoch so issued access tokens stop working.
func (s *Service) UpdateUser(ctx context.Context, actor Actor, userID string, req PatchUserRequest) (User, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return User{}, err
	}
	if req.Email != nil {
		email := NormalizeEmail(*req.Email)
		if err := ValidateEmail(email); err != nil {
			return User{}, err
		}
	}
	if req.Status != nil && !validStatus(*req.Status, UserActive, UserDisabled) {
		return User{}, fieldInvalid("status", "status must be active or disabled")
	}
	var scopes []string
	if req.Scopes != nil {
		if err := validateGrantableScopes(*req.Scopes); err != nil {
			return User{}, err
		}
		scopes = dedupe(*req.Scopes)
	}
	var groupIDs []string
	if req.GroupIDs != nil {
		groupIDs = dedupe(*req.GroupIDs)
	}
	now := s.clock.Now()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return User{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	user, err := s.store.UserForUpdate(ctx, tx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return User{}, errNotFound("user")
		}
		return User{}, errs.Internal(err)
	}
	if derefString(user.TenantID) != actor.TenantID {
		return User{}, errNotFound("user")
	}
	if req.GroupIDs != nil {
		if err := s.requireGroupsInTenant(ctx, tx, actor.TenantID, groupIDs); err != nil {
			return User{}, err
		}
	}
	before := map[string]any{"email": user.Email, "status": user.Status, "scopes": user.Scopes}
	bumpEpoch := false
	if req.Email != nil {
		user.Email = NormalizeEmail(*req.Email)
	}
	if req.Status != nil && *req.Status != user.Status {
		user.Status = *req.Status
		bumpEpoch = true
	}
	if req.Scopes != nil && !sameStrings(scopes, user.Scopes) {
		user.Scopes = scopes
		bumpEpoch = true
	}
	if bumpEpoch {
		user.AuthEpoch++
	}
	user.UpdatedAt = now
	if err := s.store.UpdateUser(ctx, tx, user); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "users_email_key" {
			return User{}, errs.Conflict("user.email_conflict", "email already exists")
		}
		return User{}, errs.Internal(err)
	}
	if req.GroupIDs != nil {
		if err := s.store.ReplaceUserGroups(ctx, tx, user.ID, actor.TenantID, groupIDs, now); err != nil {
			return User{}, errs.Internal(err)
		}
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: actor.TenantID, Action: "user.update", ResourceType: "user", ResourceID: user.ID,
		Before: before, After: map[string]any{"email": user.Email, "status": user.Status, "scopes": user.Scopes},
	}); err != nil {
		return User{}, err
	}
	s.publishChange(ctx, tx, actor.TenantID, user.ID)
	if req.GroupIDs != nil {
		s.publishAuthzChange(ctx, tx, actor.TenantID, user.ID)
	}
	if err := tx.Commit(ctx); err != nil {
		return User{}, errs.Internal(err)
	}
	s.invalidateUsers(user.ID)
	return user, nil
}

// ResetPassword sets a new password, bumps auth_epoch and revokes every refresh
// family of the user.
func (s *Service) ResetPassword(ctx context.Context, actor Actor, userID, newPassword string) error {
	if err := s.requireTenantAdmin(actor); err != nil {
		return err
	}
	if err := ValidatePassword(newPassword); err != nil {
		return err
	}
	hash, err := s.hasher.Hash(newPassword)
	if err != nil {
		return errs.Internal(err)
	}
	now := s.clock.Now()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	user, err := s.store.UserForUpdate(ctx, tx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("user")
		}
		return errs.Internal(err)
	}
	if derefString(user.TenantID) != actor.TenantID {
		return errNotFound("user")
	}
	if err := s.store.UpdatePassword(ctx, tx, user.ID, hash, user.AuthEpoch+1, now); err != nil {
		return errs.Internal(err)
	}
	revoked, err := s.store.RevokeUserTokens(ctx, tx, user.ID, now)
	if err != nil {
		return errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: actor.TenantID, Action: "user.password_reset", ResourceType: "user", ResourceID: user.ID,
		After: map[string]any{"revoked_refresh_tokens": revoked},
	}); err != nil {
		return err
	}
	s.publishChange(ctx, tx, actor.TenantID, user.ID)
	if err := tx.Commit(ctx); err != nil {
		return errs.Internal(err)
	}
	s.invalidateUsers(user.ID)
	return nil
}

// requireGroupsInTenant rejects group IDs that do not belong to the tenant.
func (s *Service) requireGroupsInTenant(ctx context.Context, q querier, tenantID string, groupIDs []string) error {
	if len(groupIDs) == 0 {
		return nil
	}
	found, err := s.store.GroupsByIDs(ctx, q, tenantID, groupIDs)
	if err != nil {
		return errs.Internal(err)
	}
	if len(found) == len(groupIDs) {
		return nil
	}
	return fieldInvalid("group_ids", "group does not belong to this tenant")
}

func dedupe(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, v := range a {
		seen[v]++
	}
	for _, v := range b {
		seen[v]--
		if seen[v] < 0 {
			return false
		}
	}
	return true
}
