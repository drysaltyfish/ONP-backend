package policy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Event kinds consumed and published by the authorization slice. They mirror
// the identity slice constants; the bus dispatches by string kind.
const (
	// EventAuthzChanged announces that roles, bindings, group membership or
	// user scopes changed, so every instance must drop its decision cache.
	EventAuthzChanged = "authz.changed"
	// EventAuthChanged announces authentication-state changes that also affect
	// the cached grants of a user.
	EventAuthChanged = "auth.changed"
)

// scopeTenantAdmin mirrors identity.ScopeTenantAdmin. The literal keeps the
// dependency direction: the policy slice does not import the identity domain.
const scopeTenantAdmin = "tenant_admin"

// Deps is the composition input of the authorization service.
type Deps struct {
	Pool  *pgxpool.Pool
	Clock clock.Clock
	IDs   idgen.Generator
	Audit ports.AuditSink
	Log   *slog.Logger
	// CacheTTL bounds how long a missed invalidation can go unnoticed.
	CacheTTL time.Duration
	// Fields lets the data-model slice validate that a table-scoped role only
	// references fields of that table. Nil means "not available yet".
	Fields FieldChecker
	// Resources lets the data-model slice validate app and table existence
	// for bindings. Nil means "not available yet" (M1 has no apps table).
	Resources ResourceChecker
}

// Service is the single authorization layer. Handlers ask it instead of
// writing permission branches of their own.
type Service struct {
	pool      *pgxpool.Pool
	store     *Store
	clock     clock.Clock
	ids       idgen.Generator
	audit     ports.AuditSink
	log       *slog.Logger
	cache     *decisionCache
	fields    FieldChecker
	resources ResourceChecker
}

// New builds the authorization service.
func New(d Deps) *Service {
	clk := d.Clock
	if clk == nil {
		clk = clock.System{}
	}
	ids := d.IDs
	if ids == nil {
		ids = idgen.NewULID()
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	audit := d.Audit
	if audit == nil {
		audit = ports.LogAudit{Log: log}
	}
	return &Service{
		pool:      d.Pool,
		store:     NewStore(d.Pool),
		clock:     clk,
		ids:       ids,
		audit:     audit,
		log:       log,
		cache:     newDecisionCache(d.CacheTTL, func() time.Time { return clk.Now() }),
		fields:    d.Fields,
		resources: d.Resources,
	}
}

// --- decisions ---

// SubjectFrom builds the caller's subject from the authenticated request
// context, resolving the groups the user belongs to.
func (s *Service) SubjectFrom(ctx context.Context) (Subject, error) {
	userID := reqctx.UserID(ctx)
	if userID == "" {
		return Subject{}, errs.Unauthorized("auth.token_missing", "missing bearer token")
	}
	tenantID := reqctx.TenantID(ctx)
	groups, err := s.store.GroupIDs(ctx, s.pool, tenantID, userID)
	if err != nil {
		return Subject{}, errs.Internal(err)
	}
	return Subject{TenantID: tenantID, UserID: userID, GroupIDs: groups}, nil
}

// Decide answers one authorization question for an already resolved subject.
func (s *Service) Decide(ctx context.Context, sub Subject, res Resource, perm Permission) (Decision, error) {
	grants, err := s.grantsFor(ctx, sub, res)
	if err != nil {
		return Decision{}, err
	}
	return Evaluate(grants, sub, res, perm), nil
}

// Describe returns the effective actions, merged row predicate and field sets
// for one resource. fields is the candidate field list owned by the caller.
func (s *Service) Describe(ctx context.Context, sub Subject, res Resource, fields []string) (Description, error) {
	grants, err := s.grantsFor(ctx, sub, res)
	if err != nil {
		return Description{}, err
	}
	return DescribeGrants(grants, sub, res, fields), nil
}

// CheckField answers the field-level question for one field.
func (s *Service) CheckField(ctx context.Context, sub Subject, res Resource, fieldID string, mode FieldMode) (Decision, error) {
	grants, err := s.grantsFor(ctx, sub, res)
	if err != nil {
		return Decision{}, err
	}
	return CheckField(grants, sub, res, fieldID, mode), nil
}

// grantsFor loads (or caches) the grants of one subject on one resource.
func (s *Service) grantsFor(ctx context.Context, sub Subject, res Resource) ([]Grant, error) {
	if sub.UserID == "" {
		return nil, errs.Unauthorized("auth.token_missing", "missing bearer token")
	}
	if grants, ok := s.cache.get(sub.TenantID, sub.UserID, res.Type, res.ID); ok {
		return grants, nil
	}
	epoch := s.cache.epoch(sub.TenantID)
	grants, err := s.store.Grants(ctx, s.pool, sub.TenantID, res.AppID, res.TableID, sub.UserID, sub.GroupIDs)
	if err != nil {
		return nil, errs.Internal(err)
	}
	s.cache.put(sub.TenantID, sub.UserID, res.Type, res.ID, epoch, grants)
	return grants, nil
}

// OnEvent drops cached grants when another instance reports a change. The
// event is a hint: losing it costs at most one CacheTTL of staleness.
func (s *Service) OnEvent(_ context.Context, ev ports.Event) {
	switch ev.Kind {
	case EventAuthzChanged, EventAuthChanged:
	default:
		return
	}
	if ev.TenantID == "" {
		s.cache.invalidateAll()
		return
	}
	s.cache.invalidateTenant(ev.TenantID)
}

// CacheStats exposes hit/miss counters for tests and benchmarks.
func (s *Service) CacheStats() (hits, misses int64) { return s.cache.stats() }

// --- app composition (ticket 06) ---

// SeedSystemRoles creates the four system roles of a newly created app inside
// the caller's transaction and returns them in presentation order. It is a
// composition helper: app creation authorizes the caller, not this function.
func (s *Service) SeedSystemRoles(ctx context.Context, tx pgx.Tx, tenantID, appID string) ([]Role, error) {
	now := s.clock.Now()
	roles := make([]Role, 0, len(SystemRoles()))
	for _, name := range SystemRoles() {
		role := Role{
			ID:          s.ids.New(),
			TenantID:    tenantID,
			AppID:       appID,
			Name:        SystemRoleName(name),
			System:      true,
			Permissions: SystemRolePermissions(name),
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		if err := s.store.CreateRole(ctx, tx, role); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "roles_app_name_key" {
				return nil, errRoleNameConflict()
			}
			return nil, errs.Internal(err)
		}
		roles = append(roles, role)
	}
	s.publishAuthzChanged(ctx, tx, tenantID)
	return roles, nil
}

// EnsureOwnerBinding binds the app creator to the seeded owner role on the app
// inside the caller's transaction. Repeated calls are idempotent.
func (s *Service) EnsureOwnerBinding(ctx context.Context, tx pgx.Tx, tenantID, appID, userID string) (RoleBinding, error) {
	role, err := s.store.RoleByName(ctx, tx, tenantID, appID, SystemRoleName(SystemOwner))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RoleBinding{}, errNotFound("owner role")
		}
		return RoleBinding{}, errs.Internal(err)
	}
	binding := RoleBinding{
		ID:            s.ids.New(),
		TenantID:      tenantID,
		AppID:         appID,
		RoleID:        role.ID,
		PrincipalType: PrincipalUser,
		PrincipalID:   userID,
		ResourceType:  BindApp,
		ResourceID:    appID,
		CreatedAt:     s.clock.Now(),
	}
	created, err := s.store.InsertBinding(ctx, tx, binding)
	if err != nil {
		return RoleBinding{}, errs.Internal(err)
	}
	if !created {
		existing, err := s.store.BindingByUnique(ctx, tx, binding)
		if err != nil {
			return RoleBinding{}, errs.Internal(err)
		}
		return existing, nil
	}
	s.publishAuthzChanged(ctx, tx, tenantID)
	return binding, nil
}

// --- role management ---

// RoleInput is the request body of role creation.
type RoleInput struct {
	Name         string              `json:"name"`
	Permissions  map[string][]string `json:"permissions"`
	RowPredicate json.RawMessage     `json:"row_predicate,omitempty"`
	FieldPerms   json.RawMessage     `json:"field_perms,omitempty"`
}

// RolePatch is the request body of role updates. Absent members are untouched;
// an explicit null clears row_predicate or field_perms.
type RolePatch struct {
	Name         *string         `json:"name"`
	Permissions  json.RawMessage `json:"permissions"`
	RowPredicate json.RawMessage `json:"row_predicate"`
	FieldPerms   json.RawMessage `json:"field_perms"`
}

func parseRoleInput(in RoleInput) (Permissions, map[string]any, FieldPerms, error) {
	if err := ValidateRoleName(in.Name); err != nil {
		return nil, nil, nil, err
	}
	permissions, err := ParsePermissions(in.Permissions)
	if err != nil {
		return nil, nil, nil, err
	}
	predicate, err := ParsePredicate(in.RowPredicate)
	if err != nil {
		return nil, nil, nil, err
	}
	fieldPerms, err := ParseFieldPerms(in.FieldPerms)
	if err != nil {
		return nil, nil, nil, err
	}
	return permissions, predicate, fieldPerms, nil
}

// CreateRole creates a custom role in an app.
func (s *Service) CreateRole(ctx context.Context, appID string, in RoleInput) (Role, error) {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return Role{}, err
	}
	permissions, predicate, fieldPerms, err := parseRoleInput(in)
	if err != nil {
		return Role{}, err
	}
	now := s.clock.Now()
	role := Role{
		ID: s.ids.New(), TenantID: sub.TenantID, AppID: appID,
		Name: strings.TrimSpace(in.Name), Permissions: permissions,
		RowPredicate: predicate, FieldPerms: fieldPerms,
		CreatedAt: now, UpdatedAt: now,
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Role{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.store.CreateRole(ctx, tx, role); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "roles_app_name_key" {
			return Role{}, errRoleNameConflict()
		}
		return Role{}, errs.Internal(err)
	}
	if err := s.auditEvent(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "role.create", ResourceType: "role", ResourceID: role.ID,
		After: map[string]any{"app_id": appID, "name": role.Name, "permissions": role.Permissions},
	}); err != nil {
		return Role{}, err
	}
	s.publishAuthzChanged(ctx, tx, sub.TenantID)
	if err := tx.Commit(ctx); err != nil {
		return Role{}, errs.Internal(err)
	}
	s.cache.invalidateTenant(sub.TenantID)
	return role, nil
}

// ListRoles lists every role of an app.
func (s *Service) ListRoles(ctx context.Context, appID string) ([]Role, error) {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return nil, err
	}
	roles, err := s.store.Roles(ctx, s.pool, sub.TenantID, appID)
	if err != nil {
		return nil, errs.Internal(err)
	}
	return roles, nil
}

// GetRole loads one role of an app.
func (s *Service) GetRole(ctx context.Context, appID, roleID string) (Role, error) {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return Role{}, err
	}
	role, err := s.store.Role(ctx, s.pool, sub.TenantID, appID, roleID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Role{}, errNotFound("role")
		}
		return Role{}, errs.Internal(err)
	}
	return role, nil
}

// UpdateRole patches an app role. System roles keep their name but may change
// their row predicate and field permissions.
func (s *Service) UpdateRole(ctx context.Context, appID, roleID string, patch RolePatch) (Role, error) {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return Role{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Role{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	role, err := s.store.RoleForUpdate(ctx, tx, sub.TenantID, appID, roleID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Role{}, errNotFound("role")
		}
		return Role{}, errs.Internal(err)
	}
	before := map[string]any{"name": role.Name, "permissions": role.Permissions,
		"row_predicate": role.RowPredicate, "field_perms": role.FieldPerms}

	if patch.Name != nil {
		name := strings.TrimSpace(*patch.Name)
		if role.System && name != role.Name {
			return Role{}, errRoleSystem()
		}
		if err := ValidateRoleName(name); err != nil {
			return Role{}, err
		}
		role.Name = name
	}
	if patch.Permissions != nil {
		var raw map[string][]string
		if err := json.Unmarshal(patch.Permissions, &raw); err != nil {
			return Role{}, fieldError("permissions", "permissions must map resource types to action arrays")
		}
		permissions, err := ParsePermissions(raw)
		if err != nil {
			return Role{}, err
		}
		role.Permissions = permissions
	}
	if patch.RowPredicate != nil {
		predicate, err := ParsePredicate(patch.RowPredicate)
		if err != nil {
			return Role{}, err
		}
		role.RowPredicate = predicate
	}
	if patch.FieldPerms != nil {
		fieldPerms, err := ParseFieldPerms(patch.FieldPerms)
		if err != nil {
			return Role{}, err
		}
		role.FieldPerms = fieldPerms
	}
	role.UpdatedAt = s.clock.Now()
	if err := s.store.UpdateRole(ctx, tx, role); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "roles_app_name_key" {
			return Role{}, errRoleNameConflict()
		}
		return Role{}, errs.Internal(err)
	}
	if err := s.auditEvent(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "role.update", ResourceType: "role", ResourceID: role.ID,
		Before: before,
		After: map[string]any{"name": role.Name, "permissions": role.Permissions,
			"row_predicate": role.RowPredicate, "field_perms": role.FieldPerms},
	}); err != nil {
		return Role{}, err
	}
	s.publishAuthzChanged(ctx, tx, sub.TenantID)
	if err := tx.Commit(ctx); err != nil {
		return Role{}, errs.Internal(err)
	}
	s.cache.invalidateTenant(sub.TenantID)
	return role, nil
}

// DeleteRole removes an unbound custom role. System roles and still bound
// roles are refused with 409.
func (s *Service) DeleteRole(ctx context.Context, appID, roleID string) error {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	role, err := s.store.RoleForUpdate(ctx, tx, sub.TenantID, appID, roleID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("role")
		}
		return errs.Internal(err)
	}
	if role.System {
		return errRoleSystem()
	}
	bound, err := s.store.CountRoleBindings(ctx, tx, role.ID)
	if err != nil {
		return errs.Internal(err)
	}
	if bound > 0 {
		return errRoleBound()
	}
	if _, err := s.store.DeleteRole(ctx, tx, sub.TenantID, appID, role.ID); err != nil {
		return errs.Internal(err)
	}
	if err := s.auditEvent(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "role.delete", ResourceType: "role", ResourceID: role.ID,
		Before: map[string]any{"name": role.Name, "permissions": role.Permissions},
	}); err != nil {
		return err
	}
	s.publishAuthzChanged(ctx, tx, sub.TenantID)
	if err := tx.Commit(ctx); err != nil {
		return errs.Internal(err)
	}
	s.cache.invalidateTenant(sub.TenantID)
	return nil
}

// --- bindings ---

// ListBindings lists the bindings of an app.
func (s *Service) ListBindings(ctx context.Context, appID string) ([]RoleBinding, error) {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return nil, err
	}
	bindings, err := s.store.Bindings(ctx, s.pool, sub.TenantID, appID)
	if err != nil {
		return nil, errs.Internal(err)
	}
	return bindings, nil
}

// CreateBinding attaches a role to a user or group. Repeated identical
// bindings return the existing record.
func (s *Service) CreateBinding(ctx context.Context, appID string, req RoleBinding) (RoleBinding, error) {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return RoleBinding{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return RoleBinding{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	role, err := s.store.Role(ctx, tx, sub.TenantID, appID, req.RoleID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RoleBinding{}, errNotFound("role")
		}
		return RoleBinding{}, errs.Internal(err)
	}
	if err := ValidateBindingForRole(role, req); err != nil {
		return RoleBinding{}, err
	}
	if req.ResourceType == BindApp && req.ResourceID != appID {
		return RoleBinding{}, errNotFound("app")
	}
	if err := s.checkBindingFields(ctx, tx, sub.TenantID, appID, role, req); err != nil {
		return RoleBinding{}, err
	}
	if err := s.checkPrincipal(ctx, tx, sub.TenantID, req); err != nil {
		return RoleBinding{}, err
	}

	binding := RoleBinding{
		ID:            s.ids.New(),
		TenantID:      sub.TenantID,
		AppID:         appID,
		RoleID:        role.ID,
		PrincipalType: req.PrincipalType,
		PrincipalID:   req.PrincipalID,
		ResourceType:  req.ResourceType,
		ResourceID:    req.ResourceID,
		CreatedAt:     s.clock.Now(),
	}
	created, err := s.store.InsertBinding(ctx, tx, binding)
	if err != nil {
		return RoleBinding{}, errs.Internal(err)
	}
	if !created {
		existing, err := s.store.BindingByUnique(ctx, tx, binding)
		if err != nil {
			return RoleBinding{}, errs.Internal(err)
		}
		return existing, nil
	}
	if err := s.auditEvent(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "role.binding.create", ResourceType: "role_binding", ResourceID: binding.ID,
		After: map[string]any{
			"app_id": appID, "role_id": role.ID, "principal_type": binding.PrincipalType,
			"principal_id": binding.PrincipalID, "resource_type": binding.ResourceType,
			"resource_id": binding.ResourceID,
		},
	}); err != nil {
		return RoleBinding{}, err
	}
	s.publishAuthzChanged(ctx, tx, sub.TenantID)
	if err := tx.Commit(ctx); err != nil {
		return RoleBinding{}, errs.Internal(err)
	}
	s.cache.invalidateTenant(sub.TenantID)
	return binding, nil
}

// DeleteBinding revokes one binding.
func (s *Service) DeleteBinding(ctx context.Context, appID, bindingID string) error {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	binding, err := s.store.Binding(ctx, tx, sub.TenantID, appID, bindingID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("role binding")
		}
		return errs.Internal(err)
	}
	if _, err := s.store.DeleteBinding(ctx, tx, sub.TenantID, appID, binding.ID); err != nil {
		return errs.Internal(err)
	}
	if err := s.auditEvent(ctx, tx, ports.AuditEvent{
		TenantID: sub.TenantID, Action: "role.binding.delete", ResourceType: "role_binding", ResourceID: binding.ID,
		Before: map[string]any{"role_id": binding.RoleID, "principal_type": binding.PrincipalType,
			"principal_id": binding.PrincipalID, "resource_type": binding.ResourceType,
			"resource_id": binding.ResourceID},
	}); err != nil {
		return err
	}
	s.publishAuthzChanged(ctx, tx, sub.TenantID)
	if err := tx.Commit(ctx); err != nil {
		return errs.Internal(err)
	}
	s.cache.invalidateTenant(sub.TenantID)
	return nil
}

// checkBindingFields validates a table binding: the table must exist (once the
// data-model slice provides the checker) and every field referenced by the
// role must belong to that table.
func (s *Service) checkBindingFields(ctx context.Context, q db.Querier, tenantID, appID string, role Role, req RoleBinding) error {
	if req.ResourceType != BindTable {
		return nil
	}
	if s.resources != nil {
		ok, err := s.resources.Exists(ctx, q, tenantID, appID, string(BindTable), req.ResourceID)
		if err != nil {
			return errs.Internal(err)
		}
		if !ok {
			return errNotFound("table")
		}
	}
	fields := ReferencedFields(role.RowPredicate, role.FieldPerms)
	if len(fields) == 0 || s.fields == nil {
		return nil
	}
	missing, err := s.fields.MissingFields(ctx, q, tenantID, req.ResourceID, fields)
	if err != nil {
		return errs.Internal(err)
	}
	if len(missing) == 0 {
		return nil
	}
	details := make([]map[string]any, 0, len(missing))
	for _, id := range missing {
		details = append(details, errs.FieldError("field_perms", "field does not belong to the bound table: "+id))
	}
	return errs.Fields("role references fields that are not part of the bound table", details)
}

// checkPrincipal validates that the bound user or group belongs to the tenant.
func (s *Service) checkPrincipal(ctx context.Context, q db.Querier, tenantID string, req RoleBinding) error {
	var (
		exists bool
		err    error
		kind   string
	)
	switch req.PrincipalType {
	case PrincipalUser:
		kind = "user"
		exists, err = s.store.UserExists(ctx, q, tenantID, req.PrincipalID)
	case PrincipalGroup:
		kind = "group"
		exists, err = s.store.GroupExists(ctx, q, tenantID, req.PrincipalID)
	default:
		return fieldError("principal_type", "principal_type must be user or group")
	}
	if err != nil {
		return errs.Internal(err)
	}
	if !exists {
		return errNotFound(kind)
	}
	return nil
}

// Authorize is the route-level helper business handlers use: it resolves the
// caller's subject, decides perm on the already located resource (the caller
// supplies tenant, app and table ownership) and returns the typed error to
// render. Handlers keep no permission branches of their own.
func (s *Service) Authorize(ctx context.Context, res Resource, perm Permission) (Subject, error) {
	sub, err := s.SubjectFrom(ctx)
	if err != nil {
		return Subject{}, err
	}
	decision, err := s.Decide(ctx, sub, res, perm)
	if err != nil {
		return Subject{}, err
	}
	if !decision.Allowed {
		return Subject{}, ErrorFor(decision)
	}
	return sub, nil
}

// DescribeFor is Authorize plus the effective description: the query layer
// calls it before reading records so the row predicate and field trimming come
// from the single policy layer.
func (s *Service) DescribeFor(ctx context.Context, res Resource, fields []string) (Description, error) {
	sub, err := s.SubjectFrom(ctx)
	if err != nil {
		return Description{}, err
	}
	return s.Describe(ctx, sub, res, fields)
}

// --- authorization of the management surface ---

// requirePolicyManage authorizes role and binding management: the tenant
// administrator scope, or role:manage on the app through a binding.
func (s *Service) requirePolicyManage(ctx context.Context, appID string) (Subject, error) {
	sub, err := s.SubjectFrom(ctx)
	if err != nil {
		return Subject{}, err
	}
	if sub.TenantID == "" {
		return Subject{}, errs.Forbidden(CodeScopeInsufficient, "tenant context is required to manage app roles")
	}
	if reqctx.HasScope(ctx, scopeTenantAdmin) {
		return sub, nil
	}
	decision, err := s.Decide(ctx, sub, Resource{
		Type: ResourceRole, ID: appID, TenantID: sub.TenantID, AppID: appID,
	}, PermRoleManage)
	if err != nil {
		return Subject{}, err
	}
	if !decision.Allowed {
		return Subject{}, ErrorFor(decision)
	}
	return sub, nil
}

// --- seams consumed by other slices ---

// AppIDsForSubject lists the apps in which the subject holds a binding. Ticket
// 06 merges it into /auth/me with the app metadata it owns.
func (s *Service) AppIDsForSubject(ctx context.Context, sub Subject) ([]string, error) {
	if sub.TenantID == "" {
		return []string{}, nil
	}
	ids, err := s.store.AppIDs(ctx, s.pool, sub.TenantID, sub.UserID, sub.GroupIDs)
	if err != nil {
		return nil, errs.Internal(err)
	}
	return ids, nil
}

// GroupBound reports whether a group still holds a role binding. The identity
// slice uses it to answer 409 group.bound when deleting a group.
func (s *Service) GroupBound(ctx context.Context, tenantID, groupID string) (bool, error) {
	n, err := s.store.CountPrincipalBindings(ctx, s.pool, tenantID, PrincipalGroup, groupID)
	if err != nil {
		return false, errs.Internal(err)
	}
	return n > 0, nil
}

// GroupBoundError is the typed 409 returned when a bound group is deleted.
func GroupBoundError() error { return errGroupBound() }

// --- internals ---

// auditEvent appends one entry inside the caller's transaction. A non-nil
// return must abort the business write: an audit append failure rolls the
// change back instead of letting it commit unexplained.
func (s *Service) auditEvent(ctx context.Context, tx pgx.Tx, ev ports.AuditEvent) error {
	if ev.TenantID == "" {
		ev.TenantID = reqctx.TenantID(ctx)
	}
	if ev.ActorID == "" {
		ev.ActorID = reqctx.UserID(ctx)
	}
	if ev.RequestID == "" {
		ev.RequestID = reqctx.RequestID(ctx)
	}
	if ev.At.IsZero() {
		ev.At = s.clock.Now()
	}
	if err := s.audit.Record(ctx, tx, ev); err != nil {
		s.log.ErrorContext(ctx, "audit append rejected; rolling back the business write",
			"action", ev.Action, "resource_type", ev.ResourceType,
			"request_id", ev.RequestID, "error", err)
		return errs.Internal(err)
	}
	return nil
}

// publishAuthzChanged notifies peers inside the caller's transaction. A lost
// notification costs one CacheTTL of staleness, so it is never fatal.
func (s *Service) publishAuthzChanged(ctx context.Context, tx pgx.Tx, tenantID string) {
	ev := ports.Event{Kind: EventAuthzChanged, TenantID: tenantID, At: s.clock.Now()}
	if err := (events.SQLPublisher{}).Publish(ctx, tx, ev); err != nil {
		s.log.WarnContext(ctx, "failed to publish authorization change", "error", err)
	}
}
