package data

import (
	"context"
	"errors"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
)

// scopeTenantAdmin mirrors identity.ScopeTenantAdmin without importing the
// identity domain.
const scopeTenantAdmin = "tenant_admin"

// CreateApp creates an application together with its default data table, the
// primary field, the four system fields, the four system roles and the
// creator's owner binding, all in one transaction (F-MDL-001).
func (s *Service) CreateApp(ctx context.Context, in AppInput) (App, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return App{}, err
	}
	if sub.TenantID == "" {
		return App{}, errScopeInsufficient("a tenant context is required to create an app")
	}
	if err := s.checkAppCreatePolicy(ctx, sub); err != nil {
		return App{}, err
	}
	name, err := normalizeName(in.Name)
	if err != nil {
		return App{}, err
	}
	description, err := normalizeDescription(in.Description)
	if err != nil {
		return App{}, err
	}
	now := s.now()
	app := App{
		ID: s.ids.New(), TenantID: sub.TenantID, Name: name, Description: description,
		CreatedAt: now, UpdatedAt: now,
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return App{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := s.checkAppQuota(ctx, tx, sub.TenantID); err != nil {
		return App{}, err
	}
	if err := insertApp(ctx, tx, app); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "apps_tenant_name_key" {
			return App{}, errAppNameConflict()
		}
		return App{}, errs.Internal(err)
	}
	if _, _, err := s.createTableTx(ctx, tx, app, TableInput{Name: DefaultTableName}, true); err != nil {
		return App{}, err
	}
	if _, err := s.policy.SeedSystemRoles(ctx, tx, sub.TenantID, app.ID); err != nil {
		return App{}, err
	}
	if _, err := s.policy.EnsureOwnerBinding(ctx, tx, sub.TenantID, app.ID, sub.UserID); err != nil {
		return App{}, err
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "app.create", ResourceType: "app", ResourceID: app.ID,
		After: map[string]any{"name": app.Name},
	}); err != nil {
		return App{}, err
	}
	if err := s.completeIdempotency(ctx, tx, 201, app); err != nil {
		return App{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return App{}, errs.Internal(err)
	}
	return app, nil
}

// checkAppCreatePolicy applies the app.create_policy switch: all_members or
// tenant_admins.
func (s *Service) checkAppCreatePolicy(ctx context.Context, sub policy.Subject) error {
	configured := "all_members"
	if s.config != nil {
		configured = s.config.Snapshot(sub.TenantID).String(configsvc.KeyAppCreatePolicy)
	}
	if configured == "tenant_admins" && !reqctx.HasScope(ctx, scopeTenantAdmin) {
		return errScopeInsufficient("only tenant administrators may create apps")
	}
	return nil
}

func (s *Service) checkAppQuota(ctx context.Context, q db.Querier, tenantID string) error {
	if s.limits() == nil {
		return nil
	}
	current, err := countActiveApps(ctx, q, tenantID)
	if err != nil {
		return errs.Internal(err)
	}
	if err := s.limits().CheckAdd(tenantID, configsvc.KindApps, current, 1); err != nil {
		return err
	}
	return nil
}

// ListApps returns the active applications the caller may read, with the total
// number of visible applications for offset pagination.
func (s *Service) ListApps(ctx context.Context, limit, offset int) ([]App, int, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return nil, 0, err
	}
	if sub.TenantID == "" {
		return []App{}, 0, nil
	}
	ids, err := s.policy.AppIDsForSubject(ctx, sub)
	if err != nil {
		return nil, 0, err
	}
	if len(ids) == 0 {
		return []App{}, 0, nil
	}
	apps, err := appsByIDs(ctx, s.pool, sub.TenantID, ids, limit, offset)
	if err != nil {
		return nil, 0, errs.Internal(err)
	}
	total, err := countAppsByIDs(ctx, s.pool, sub.TenantID, ids)
	if err != nil {
		return nil, 0, errs.Internal(err)
	}
	return apps, total, nil
}

// AppsForUser lists every active application visible to a user. It implements
// the identity slice's AppLister seam (identity.Deps.Apps) so /auth/me can
// return the accessible applications.
func (s *Service) AppsForUser(ctx context.Context, tenantID, userID string) ([]any, error) {
	sub := policy.Subject{TenantID: tenantID, UserID: userID}
	if resolved, err := s.policy.SubjectFrom(ctx); err == nil &&
		resolved.TenantID == tenantID && resolved.UserID == userID {
		// The request context knows the caller's groups, so group bindings
		// resolve to their real visibility.
		sub = resolved
	}
	if tenantID == "" || userID == "" {
		return []any{}, nil
	}
	ids, err := s.policy.AppIDsForSubject(ctx, sub)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []any{}, nil
	}
	apps, err := appsByIDs(ctx, s.pool, tenantID, ids, 1000, 0)
	if err != nil {
		return nil, errs.Internal(err)
	}
	out := make([]any, 0, len(apps))
	for _, app := range apps {
		out = append(out, app)
	}
	return out, nil
}

// GetApp loads one active application the caller may read. An application the
// caller cannot read is reported as not found so the response does not leak
// its existence (ticket 06 acceptance).
func (s *Service) GetApp(ctx context.Context, appID string) (App, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return App{}, err
	}
	app, err := appByID(ctx, s.pool, sub.TenantID, appID, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return App{}, errNotFound("app")
		}
		return App{}, errs.Internal(err)
	}
	decision, err := s.policy.Decide(ctx, sub, appResource(app), policy.PermAppRead)
	if err != nil {
		return App{}, err
	}
	if !decision.Allowed {
		return App{}, errNotFound("app")
	}
	return app, nil
}

// UpdateApp renames an application or changes its description.
func (s *Service) UpdateApp(ctx context.Context, appID string, patch AppPatch) (App, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return App{}, err
	}
	app, err := appByID(ctx, s.pool, sub.TenantID, appID, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return App{}, errNotFound("app")
		}
		return App{}, errs.Internal(err)
	}
	if err := s.require(ctx, sub, appResource(app), policy.PermAppManage); err != nil {
		return App{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return App{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	locked, err := appForUpdate(ctx, tx, sub.TenantID, appID, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return App{}, errNotFound("app")
		}
		return App{}, errs.Internal(err)
	}
	before := map[string]any{"name": locked.Name, "description": locked.Description}
	if name, ok := patch.Name.Get(); ok && patch.Name.Set {
		normalized, err := normalizeName(name)
		if err != nil {
			return App{}, err
		}
		locked.Name = normalized
	}
	if patch.Description.Set {
		normalized, err := normalizeDescription(patch.Description.Value)
		if err != nil {
			return App{}, err
		}
		locked.Description = normalized
	}
	locked.UpdatedAt = s.now()
	if err := updateApp(ctx, tx, locked); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "apps_tenant_name_key" {
			return App{}, errAppNameConflict()
		}
		return App{}, errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "app.update", ResourceType: "app", ResourceID: locked.ID,
		Before: before, After: map[string]any{"name": locked.Name, "description": locked.Description},
	}); err != nil {
		return App{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return App{}, errs.Internal(err)
	}
	return locked, nil
}

// DeleteApp soft deletes an application. Its tables, records and bindings stay
// untouched so a restore brings everything back.
func (s *Service) DeleteApp(ctx context.Context, appID string) error {
	sub, err := s.subject(ctx)
	if err != nil {
		return err
	}
	app, err := appByID(ctx, s.pool, sub.TenantID, appID, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("app")
		}
		return errs.Internal(err)
	}
	if err := s.require(ctx, sub, appResource(app), policy.PermAppManage); err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	now := s.now()
	if err := softDeleteApp(ctx, tx, sub.TenantID, appID, now); err != nil {
		return errs.Internal(err)
	}
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "app.delete", ResourceType: "app", ResourceID: appID,
		Before: map[string]any{"name": app.Name},
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return errs.Internal(err)
	}
	return nil
}

// RestoreApp restores an application deleted within the restore window. The
// retained role bindings authorize the caller.
func (s *Service) RestoreApp(ctx context.Context, appID string) (App, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return App{}, err
	}
	app, err := appByID(ctx, s.pool, sub.TenantID, appID, true)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return App{}, errNotFound("app")
		}
		return App{}, errs.Internal(err)
	}
	if app.DeletedAt == nil {
		return app, nil
	}
	if app.DeletedAt.Before(s.restoreDeadline()) {
		return App{}, errNotFound("app")
	}
	if err := s.require(ctx, sub, appResource(app), policy.PermAppManage); err != nil {
		return App{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return App{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := appForUpdate(ctx, tx, sub.TenantID, appID, true); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return App{}, errNotFound("app")
		}
		return App{}, errs.Internal(err)
	}
	if err := s.checkAppQuota(ctx, tx, sub.TenantID); err != nil {
		return App{}, err
	}
	now := s.now()
	if err := restoreAppRow(ctx, tx, sub.TenantID, appID, now); err != nil {
		return App{}, errs.Internal(err)
	}
	app.DeletedAt = nil
	app.UpdatedAt = now
	if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "app.restore", ResourceType: "app", ResourceID: appID,
		After: map[string]any{"name": app.Name},
	}); err != nil {
		return App{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return App{}, errs.Internal(err)
	}
	return app, nil
}

// appForRead loads an active app and authorizes app:read.
func (s *Service) appForRead(ctx context.Context, appID string) (policy.Subject, App, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return policy.Subject{}, App{}, err
	}
	app, err := appByID(ctx, s.pool, sub.TenantID, appID, false)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return policy.Subject{}, App{}, errNotFound("app")
		}
		return policy.Subject{}, App{}, errs.Internal(err)
	}
	if err := s.require(ctx, sub, appResource(app), policy.PermAppRead); err != nil {
		return policy.Subject{}, App{}, err
	}
	return sub, app, nil
}

// require answers one decision for an already resolved subject.
func (s *Service) require(ctx context.Context, sub policy.Subject, res policy.Resource, perm policy.Permission) error {
	decision, err := s.policy.Decide(ctx, sub, res, perm)
	if err != nil {
		return err
	}
	if !decision.Allowed {
		return policy.ErrorFor(decision)
	}
	return nil
}

var _ = pgx.ErrNoRows
