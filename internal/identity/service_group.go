package identity

import (
	"context"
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
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := s.store.CreateGroup(ctx, tx, group); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "groups_tenant_name_key" {
				return errs.Conflict("group.name_conflict", "group name already exists")
			}
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: actor.TenantID, Action: "group.create", ResourceType: "group", ResourceID: group.ID,
			After: map[string]any{"name": group.Name},
		}); err != nil {
			return err
		}
		s.publishAuthzChange(ctx, tx, actor.TenantID)
		return nil
	})
	created, createdErr := db.One("group", group, txErr)
	if createdErr != nil {
		return Group{}, createdErr
	}
	return created, nil
}

// ListGroups pages the caller's tenant groups.
func (s *Service) ListGroups(ctx context.Context, actor Actor, limit, offset int) ([]Group, int, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return nil, 0, err
	}
	items, total, listErr := s.store.ListGroups(ctx, s.pool, actor.TenantID, limit, offset)
	items, listErr = db.One("group", items, listErr)
	if listErr != nil {
		return nil, 0, listErr
	}
	return items, total, nil
}

// GetGroup loads a group inside the caller's tenant.
func (s *Service) GetGroup(ctx context.Context, actor Actor, groupID string) (Group, error) {
	if err := s.requireTenantAdmin(actor); err != nil {
		return Group{}, err
	}
	loaded, loadErr := s.store.Group(ctx, s.pool, groupID)
	group, err := db.One("group", loaded, loadErr)
	if err != nil {
		return Group{}, err
	}
	if group.TenantID != actor.TenantID {
		return Group{}, errs.NotFound("group")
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
	var group Group
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := s.store.GroupForUpdate(ctx, tx, groupID)
		updated, err := db.One("group", row, rowErr)
		if err != nil {
			return err
		}
		if updated.TenantID != actor.TenantID {
			return errs.NotFound("group")
		}
		before := map[string]any{"name": updated.Name}
		updated.Name = strings.TrimSpace(name)
		if err := s.store.RenameGroup(ctx, tx, updated.ID, updated.Name); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "groups_tenant_name_key" {
				return errs.Conflict("group.name_conflict", "group name already exists")
			}
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: actor.TenantID, Action: "group.rename", ResourceType: "group", ResourceID: updated.ID,
			Before: before, After: map[string]any{"name": updated.Name},
		}); err != nil {
			return err
		}
		s.publishAuthzChange(ctx, tx, actor.TenantID)
		group = updated
		return nil
	})
	renamed, renamedErr := db.One("group", group, txErr)
	if renamedErr != nil {
		return Group{}, renamedErr
	}
	// The response carries the member count, which only this read-back knows
	// (GroupForUpdate reports 0 for it). A failed read-back is reported instead
	// of returning a group whose member_count silently reads as an empty group.
	full, readErr := s.store.Group(ctx, s.pool, renamed.ID)
	if full, readErr = db.One("group", full, readErr); readErr != nil {
		return Group{}, readErr
	}
	return full, nil
}

// DeleteGroup removes a group; memberships cascade and authorization consumers
// are notified.
func (s *Service) DeleteGroup(ctx context.Context, actor Actor, groupID string) error {
	if err := s.requireTenantAdmin(actor); err != nil {
		return err
	}
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := s.store.GroupForUpdate(ctx, tx, groupID)
		group, err := db.One("group", row, rowErr)
		if err != nil {
			return err
		}
		if group.TenantID != actor.TenantID {
			return errs.NotFound("group")
		}
		if s.groupGuard != nil {
			if err := s.groupGuard(ctx, actor.TenantID, group.ID); err != nil {
				return err
			}
		}
		if _, err := s.store.DeleteGroup(ctx, tx, group.ID); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: actor.TenantID, Action: "group.delete", ResourceType: "group", ResourceID: group.ID,
			Before: map[string]any{"name": group.Name},
		}); err != nil {
			return err
		}
		s.publishAuthzChange(ctx, tx, actor.TenantID)
		return nil
	})
	if _, err := db.One("group", Group{}, txErr); err != nil {
		return err
	}
	return nil
}

// GroupMembers lists the members of a group.
func (s *Service) GroupMembers(ctx context.Context, actor Actor, groupID string) ([]User, error) {
	group, err := s.GetGroup(ctx, actor, groupID)
	if err != nil {
		return nil, err
	}
	listed, listErr := s.store.GroupMembers(ctx, s.pool, group.ID)
	members, listErr := db.One("user", listed, listErr)
	if listErr != nil {
		return nil, listErr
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
	var result BatchWriteResult
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := s.store.GroupForUpdate(ctx, tx, groupID)
		group, err := db.One("group", row, rowErr)
		if err != nil {
			return err
		}
		if group.TenantID != actor.TenantID {
			return errs.NotFound("group")
		}
		users, err := s.store.UsersByIDs(ctx, tx, actor.TenantID, ids)
		if err != nil {
			users, err = db.One("user", users, err)
			return err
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
			result = BatchWriteResult{Succeeded: false, Applied: 0, Results: results}
			return nil
		}
		applied, err := s.store.AddGroupMembers(ctx, tx, group.ID, actor.TenantID, ids, now)
		if err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: actor.TenantID, Action: "group.member_add", ResourceType: "group", ResourceID: group.ID,
			After: map[string]any{"user_ids": ids, "applied": applied},
		}); err != nil {
			return err
		}
		s.publishAuthzChange(ctx, tx, actor.TenantID, ids...)
		result = BatchWriteResult{Succeeded: true, Applied: int(applied), Results: results}
		return nil
	})
	if _, err := db.One("group", Group{}, txErr); err != nil {
		return BatchWriteResult{}, err
	}
	return result, nil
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
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := s.store.GroupForUpdate(ctx, tx, groupID)
		group, err := db.One("group", row, rowErr)
		if err != nil {
			return err
		}
		if group.TenantID != actor.TenantID {
			return errs.NotFound("group")
		}
		removed, err := s.store.RemoveGroupMembers(ctx, tx, group.ID, ids)
		if err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: actor.TenantID, Action: "group.member_remove", ResourceType: "group", ResourceID: group.ID,
			After: map[string]any{"user_ids": ids, "removed": removed},
		}); err != nil {
			return err
		}
		s.publishAuthzChange(ctx, tx, actor.TenantID, ids...)
		return nil
	})
	if _, err := db.One("group", Group{}, txErr); err != nil {
		return err
	}
	return nil
}
