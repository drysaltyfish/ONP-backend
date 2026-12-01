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

// CreateGroup creates a tenant group.
func (s *Service) CreateGroup(ctx context.Context, actor Actor, name string) (Group, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return Group{}, err
	}
	if err := ValidateGroupName(name); err != nil {
		return Group{}, err
	}
	now := s.clock.Now()
	group := Group{ID: s.ids.New(), TenantID: actor.TenantID, Name: strings.TrimSpace(name), CreatedAt: now}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Group{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.store.CreateGroup(ctx, tx, group); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "groups_tenant_name_key" {
			return Group{}, errs.Conflict("group.name_conflict", "group name already exists")
		}
		return Group{}, errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: actor.TenantID, Action: "group.create", ResourceType: "group", ResourceID: group.ID,
		After: map[string]any{"name": group.Name},
	}); err != nil {
		return Group{}, err
	}
	s.publishAuthzChange(ctx, tx, actor.TenantID)
	if err := tx.Commit(ctx); err != nil {
		return Group{}, errs.Internal(err)
	}
	return group, nil
}

// ListGroups pages the caller's tenant groups.
func (s *Service) ListGroups(ctx context.Context, actor Actor, limit, offset int) ([]Group, int, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return nil, 0, err
	}
	items, total, err := s.store.ListGroups(ctx, s.pool, actor.TenantID, limit, offset)
	if err != nil {
		return nil, 0, errs.Internal(err)
	}
	return items, total, nil
}

// GetGroup loads a group inside the caller's tenant.
func (s *Service) GetGroup(ctx context.Context, actor Actor, groupID string) (Group, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return Group{}, err
	}
	group, err := s.store.Group(ctx, s.pool, groupID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Group{}, errNotFound("group")
		}
		return Group{}, errs.Internal(err)
	}
	if group.TenantID != actor.TenantID {
		return Group{}, errNotFound("group")
	}
	return group, nil
}

// RenameGroup changes a group name.
func (s *Service) RenameGroup(ctx context.Context, actor Actor, groupID, name string) (Group, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return Group{}, err
	}
	if err := ValidateGroupName(name); err != nil {
		return Group{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Group{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	group, err := s.store.GroupForUpdate(ctx, tx, groupID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Group{}, errNotFound("group")
		}
		return Group{}, errs.Internal(err)
	}
	if group.TenantID != actor.TenantID {
		return Group{}, errNotFound("group")
	}
	before := map[string]any{"name": group.Name}
	group.Name = strings.TrimSpace(name)
	if err := s.store.RenameGroup(ctx, tx, group.ID, group.Name); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "groups_tenant_name_key" {
			return Group{}, errs.Conflict("group.name_conflict", "group name already exists")
		}
		return Group{}, errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: actor.TenantID, Action: "group.rename", ResourceType: "group", ResourceID: group.ID,
		Before: before, After: map[string]any{"name": group.Name},
	}); err != nil {
		return Group{}, err
	}
	s.publishAuthzChange(ctx, tx, actor.TenantID)
	if err := tx.Commit(ctx); err != nil {
		return Group{}, errs.Internal(err)
	}
	if full, err := s.store.Group(ctx, s.pool, group.ID); err == nil {
		group = full
	}
	return group, nil
}

// DeleteGroup removes a group; memberships cascade and authorization consumers
// are notified.
func (s *Service) DeleteGroup(ctx context.Context, actor Actor, groupID string) error {
	if err := s.requireTenantAdmin(actor); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	group, err := s.store.GroupForUpdate(ctx, tx, groupID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("group")
		}
		return errs.Internal(err)
	}
	if group.TenantID != actor.TenantID {
		return errNotFound("group")
	}
	if s.groupGuard != nil {
		if err := s.groupGuard(ctx, actor.TenantID, group.ID); err != nil {
			return err
		}
	}
	if _, err := s.store.DeleteGroup(ctx, tx, group.ID); err != nil {
		return errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: actor.TenantID, Action: "group.delete", ResourceType: "group", ResourceID: group.ID,
		Before: map[string]any{"name": group.Name},
	}); err != nil {
		return err
	}
	s.publishAuthzChange(ctx, tx, actor.TenantID)
	if err := tx.Commit(ctx); err != nil {
		return errs.Internal(err)
	}
	return nil
}

// GroupMembers lists the members of a group.
func (s *Service) GroupMembers(ctx context.Context, actor Actor, groupID string) ([]User, error) {
	group, err := s.GetGroup(ctx, actor, groupID)
	if err != nil {
		return nil, err
	}
	members, err := s.store.GroupMembers(ctx, s.pool, group.ID)
	if err != nil {
		return nil, errs.Internal(err)
	}
	return members, nil
}

// AddGroupMembers adds up to 100 members in one transaction. Duplicate
// memberships are idempotent; any unknown user rolls the whole batch back and
// is reported per item.
func (s *Service) AddGroupMembers(ctx context.Context, actor Actor, groupID string, userIDs []string) (BatchWriteResult, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return BatchWriteResult{}, err
	}
	ids := dedupe(userIDs)
	if len(ids) == 0 {
		return BatchWriteResult{}, fieldInvalid("user_ids", "user_ids is required")
	}
	if len(ids) > MaxBatchMembers {
		return BatchWriteResult{}, fieldInvalid("user_ids", "at most 100 users per batch")
	}
	now := s.clock.Now()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return BatchWriteResult{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	group, err := s.store.GroupForUpdate(ctx, tx, groupID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return BatchWriteResult{}, errNotFound("group")
		}
		return BatchWriteResult{}, errs.Internal(err)
	}
	if group.TenantID != actor.TenantID {
		return BatchWriteResult{}, errNotFound("group")
	}
	users, err := s.store.UsersByIDs(ctx, tx, actor.TenantID, ids)
	if err != nil {
		return BatchWriteResult{}, errs.Internal(err)
	}
	known := make(map[string]struct{}, len(users))
	for _, u := range users {
		known[u.ID] = struct{}{}
	}
	results := make([]BatchItem, 0, len(ids))
	missing := false
	for i, id := range ids {
		if _, ok := known[id]; ok {
			results = append(results, BatchItem{Index: i, Status: "ok"})
			continue
		}
		missing = true
		results = append(results, BatchItem{Index: i, Status: "error",
			Error: &itemError{Code: "resource.not_found", Message: "user not found"}})
	}
	if missing {
		return BatchWriteResult{Succeeded: false, Applied: 0, Results: results}, nil
	}
	applied, err := s.store.AddGroupMembers(ctx, tx, group.ID, actor.TenantID, ids, now)
	if err != nil {
		return BatchWriteResult{}, errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: actor.TenantID, Action: "group.member_add", ResourceType: "group", ResourceID: group.ID,
		After: map[string]any{"user_ids": ids, "applied": applied},
	}); err != nil {
		return BatchWriteResult{}, err
	}
	s.publishAuthzChange(ctx, tx, actor.TenantID, ids...)
	if err := tx.Commit(ctx); err != nil {
		return BatchWriteResult{}, errs.Internal(err)
	}
	return BatchWriteResult{Succeeded: true, Applied: int(applied), Results: results}, nil
}

// RemoveGroupMembers removes up to 100 members in one transaction.
func (s *Service) RemoveGroupMembers(ctx context.Context, actor Actor, groupID string, userIDs []string) error {
	if err := s.requireTenantAdmin(actor); err != nil {
		return err
	}
	ids := dedupe(userIDs)
	if len(ids) == 0 {
		return fieldInvalid("user_ids", "user_ids is required")
	}
	if len(ids) > MaxBatchMembers {
		return fieldInvalid("user_ids", "at most 100 users per batch")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	group, err := s.store.GroupForUpdate(ctx, tx, groupID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("group")
		}
		return errs.Internal(err)
	}
	if group.TenantID != actor.TenantID {
		return errNotFound("group")
	}
	removed, err := s.store.RemoveGroupMembers(ctx, tx, group.ID, ids)
	if err != nil {
		return errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: actor.TenantID, Action: "group.member_remove", ResourceType: "group", ResourceID: group.ID,
		After: map[string]any{"user_ids": ids, "removed": removed},
	}); err != nil {
		return err
	}
	s.publishAuthzChange(ctx, tx, actor.TenantID, ids...)
	return tx.Commit(ctx)
}
