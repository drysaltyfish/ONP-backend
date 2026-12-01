package policy

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Event kinds consumed and published by the authorization slice. The values are
// defined once in platform/events, which is the one place the cross-slice
// contract lives; the exported aliases stay for the composition root and the
// other slices that subscribe through this package. The switch below and the
// publisher use the platform constants directly, so a change can only be made
// where every slice sees it.
const (
	// EventAuthzChanged announces that roles, bindings, group membership or
	// user scopes changed, so every instance must drop its decision cache.
	EventAuthzChanged = events.KindAuthzChanged
	// EventAuthChanged announces authentication-state changes that also affect
	// the cached grants of a user.
	EventAuthChanged = events.KindAuthChanged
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
	// PageLimits resolves the tenant page cap of the list endpoints. Nil keeps
	// the protocol maximum, which is what a single-slice composition gets.
	PageLimits pagination.LimitProvider
}

// Service is the single authorization layer. Handlers ask it instead of
// writing permission branches of their own.
type Service struct {
	pool      *pgxpool.Pool
	store     *Store
	clock     clock.Clock
	ids       idgen.Generator
	auditor   ports.Auditor
	log       *slog.Logger
	cache     *decisionCache
	fields    FieldChecker
	resources ResourceChecker
	limits    pagination.LimitProvider
}

// New builds the authorization service.
func New(d Deps) *Service {
	clk := clock.Or(d.Clock)
	ids := idgen.Or(d.IDs)
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	auditor := ports.NewAuditor(ports.AuditOr(d.Audit, log), clk, log)
	return &Service{
		pool:      d.Pool,
		store:     NewStore(d.Pool),
		clock:     clk,
		ids:       ids,
		auditor:   auditor,
		log:       log,
		cache:     newDecisionCache(d.CacheTTL, func() time.Time { return clk.Now() }),
		fields:    d.Fields,
		resources: d.Resources,
		limits:    d.PageLimits,
	}
}

// pageLimits is the page-size seam of the list endpoints. A composition without
// a configuration service passes nil, and the pagination resolver keeps the
// protocol cap then.
func (s *Service) pageLimits() pagination.LimitProvider { return s.limits }

// --- decisions ---

// SubjectFrom builds the caller's subject from the authenticated request
// context, resolving the groups the user belongs to.
func (s *Service) SubjectFrom(ctx context.Context) (Subject, error) {
	userID := reqctx.UserID(ctx)
	if userID == "" {
		return Subject{}, errs.Unauthorized("auth.token_missing", "missing bearer token")
	}
	tenantID := reqctx.TenantID(ctx)
	listed, listErr := s.store.GroupIDs(ctx, s.pool, tenantID, userID)
	groups, err := db.One("group", listed, listErr)
	if err != nil {
		return Subject{}, err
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

// grantsFor loads (or caches) the grants of one subject on one resource.
func (s *Service) grantsFor(ctx context.Context, sub Subject, res Resource) ([]Grant, error) {
	if sub.UserID == "" {
		return nil, errs.Unauthorized("auth.token_missing", "missing bearer token")
	}
	if grants, ok := s.cache.get(sub.TenantID, sub.UserID, res); ok {
		return grants, nil
	}
	epoch := s.cache.epoch(sub.TenantID)
	listed, listErr := s.store.Grants(ctx, s.pool, sub.TenantID, res.AppID, res.TableID, res.ViewID, sub.UserID, sub.GroupIDs)
	grants, err := db.One("grant", listed, listErr)
	if err != nil {
		return nil, err
	}
	s.cache.put(sub.TenantID, sub.UserID, res, epoch, grants)
	return grants, nil
}

// OnEvent drops cached grants when another instance reports a change. The
// event is a hint: losing it costs at most one CacheTTL of staleness.
func (s *Service) OnEvent(_ context.Context, ev ports.Event) {
	switch ev.Kind {
	case events.KindAuthzChanged, events.KindAuthChanged:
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
			return nil, err
		}
		roles = append(roles, role)
	}
	s.publishAuthzChanged(ctx, tx, tenantID)
	return roles, nil
}

// EnsureOwnerBinding binds the app creator to the seeded owner role on the app
// inside the caller's transaction. Repeated calls are idempotent.
func (s *Service) EnsureOwnerBinding(ctx context.Context, tx pgx.Tx, tenantID, appID, userID string) (RoleBinding, error) {
	row, rowErr := s.store.RoleByName(ctx, tx, tenantID, appID, SystemRoleName(SystemOwner))
	role, err := db.One("owner role", row, rowErr)
	if err != nil {
		return RoleBinding{}, err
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
	inserted, err := s.store.InsertBinding(ctx, tx, binding)
	if err != nil {
		return RoleBinding{}, err
	}
	if !inserted {
		row, rowErr := s.store.BindingByUnique(ctx, tx, binding)
		existing, err := db.One("role binding", row, rowErr)
		if err != nil {
			return RoleBinding{}, err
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
	sub, err := s.requirePolicyManageWrite(ctx, appID)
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
	var created Role
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := s.store.CreateRole(ctx, tx, role); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "roles_app_name_key" {
				return errRoleNameConflict()
			}
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "role.create", ResourceType: "role", ResourceID: role.ID,
			After: map[string]any{"app_id": appID, "name": role.Name, "permissions": role.Permissions},
		}); err != nil {
			return err
		}
		s.publishAuthzChanged(ctx, tx, sub.TenantID)
		created = role
		return nil
	})
	created, err = db.One("role", created, txErr)
	if err != nil {
		return Role{}, err
	}
	s.cache.invalidateTenant(sub.TenantID)
	return created, nil
}

// ListRoles lists every role of an app.
func (s *Service) ListRoles(ctx context.Context, appID string) ([]Role, error) {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return nil, err
	}
	listed, listErr := s.store.Roles(ctx, s.pool, sub.TenantID, appID)
	roles, err := db.One("role", listed, listErr)
	if err != nil {
		return nil, err
	}
	return roles, nil
}

// GetRole loads one role of an app.
func (s *Service) GetRole(ctx context.Context, appID, roleID string) (Role, error) {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return Role{}, err
	}
	row, rowErr := s.store.Role(ctx, s.pool, sub.TenantID, appID, roleID)
	role, err := db.One("role", row, rowErr)
	if err != nil {
		return Role{}, err
	}
	return role, nil
}

// UpdateRole patches an app role. System roles keep their name but may change
// their row predicate and field permissions.
func (s *Service) UpdateRole(ctx context.Context, appID, roleID string, patch RolePatch) (Role, error) {
	sub, err := s.requirePolicyManageWrite(ctx, appID)
	if err != nil {
		return Role{}, err
	}
	var updated Role
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := s.store.RoleForUpdate(ctx, tx, sub.TenantID, appID, roleID)
		role, err := db.One("role", row, rowErr)
		if err != nil {
			return err
		}
		before := map[string]any{"name": role.Name, "permissions": role.Permissions,
			"row_predicate": role.RowPredicate, "field_perms": role.FieldPerms}

		if patch.Name != nil {
			name := strings.TrimSpace(*patch.Name)
			if role.System && name != role.Name {
				return errRoleSystem()
			}
			if err := ValidateRoleName(name); err != nil {
				return err
			}
			role.Name = name
		}
		if patch.Permissions != nil {
			var raw map[string][]string
			if err := json.Unmarshal(patch.Permissions, &raw); err != nil {
				return fieldError("permissions", "permissions must map resource types to action arrays")
			}
			permissions, err := ParsePermissions(raw)
			if err != nil {
				return err
			}
			role.Permissions = permissions
		}
		if patch.RowPredicate != nil {
			predicate, err := ParsePredicate(patch.RowPredicate)
			if err != nil {
				return err
			}
			role.RowPredicate = predicate
		}
		if patch.FieldPerms != nil {
			fieldPerms, err := ParseFieldPerms(patch.FieldPerms)
			if err != nil {
				return err
			}
			role.FieldPerms = fieldPerms
		}
		role.UpdatedAt = s.clock.Now()
		if err := s.store.UpdateRole(ctx, tx, role); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "roles_app_name_key" {
				return errRoleNameConflict()
			}
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "role.update", ResourceType: "role", ResourceID: role.ID,
			Before: before,
			After: map[string]any{"name": role.Name, "permissions": role.Permissions,
				"row_predicate": role.RowPredicate, "field_perms": role.FieldPerms},
		}); err != nil {
			return err
		}
		s.publishAuthzChanged(ctx, tx, sub.TenantID)
		updated = role
		return nil
	})
	updated, err = db.One("role", updated, txErr)
	if err != nil {
		return Role{}, err
	}
	s.cache.invalidateTenant(sub.TenantID)
	return updated, nil
}

// DeleteRole removes an unbound custom role. System roles and still bound
// roles are refused with 409.
func (s *Service) DeleteRole(ctx context.Context, appID, roleID string) error {
	sub, err := s.requirePolicyManageWrite(ctx, appID)
	if err != nil {
		return err
	}
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := s.store.RoleForUpdate(ctx, tx, sub.TenantID, appID, roleID)
		role, err := db.One("role", row, rowErr)
		if err != nil {
			return err
		}
		if role.System {
			return errRoleSystem()
		}
		counted, countErr := s.store.CountRoleBindings(ctx, tx, role.ID)
		bound, err := db.One("role", counted, countErr)
		if err != nil {
			return err
		}
		if bound > 0 {
			return errRoleBound()
		}
		if _, err := s.store.DeleteRole(ctx, tx, sub.TenantID, appID, role.ID); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "role.delete", ResourceType: "role", ResourceID: role.ID,
			Before: map[string]any{"name": role.Name, "permissions": role.Permissions},
		}); err != nil {
			return err
		}
		s.publishAuthzChanged(ctx, tx, sub.TenantID)
		return nil
	})
	if _, err := db.One("role", Role{}, txErr); err != nil {
		return err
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
	listed, listErr := s.store.Bindings(ctx, s.pool, sub.TenantID, appID)
	bindings, err := db.One("role binding", listed, listErr)
	if err != nil {
		return nil, err
	}
	return bindings, nil
}

// CreateBinding attaches a role to a user or group. Repeated identical
// bindings return the existing record.
func (s *Service) CreateBinding(ctx context.Context, appID string, req RoleBinding) (RoleBinding, error) {
	sub, err := s.requirePolicyManageWrite(ctx, appID)
	if err != nil {
		return RoleBinding{}, err
	}
	var created RoleBinding
	inserted := false
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := s.store.Role(ctx, tx, sub.TenantID, appID, req.RoleID)
		role, err := db.One("role", row, rowErr)
		if err != nil {
			return err
		}
		if err := ValidateBindingForRole(role, req); err != nil {
			return err
		}
		if req.ResourceType == BindApp && req.ResourceID != appID {
			return errs.NotFound("app")
		}
		if err := s.checkBindingFields(ctx, tx, sub.TenantID, appID, role, req); err != nil {
			return err
		}
		if err := s.checkPrincipal(ctx, tx, sub.TenantID, req); err != nil {
			return err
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
		fresh, err := s.store.InsertBinding(ctx, tx, binding)
		if err != nil {
			return err
		}
		if !fresh {
			row, rowErr := s.store.BindingByUnique(ctx, tx, binding)
			existing, err := db.One("role binding", row, rowErr)
			if err != nil {
				return err
			}
			created = existing
			return nil
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "role.binding.create", ResourceType: "role_binding", ResourceID: binding.ID,
			After: map[string]any{
				"app_id": appID, "role_id": role.ID, "principal_type": binding.PrincipalType,
				"principal_id": binding.PrincipalID, "resource_type": binding.ResourceType,
				"resource_id": binding.ResourceID,
			},
		}); err != nil {
			return err
		}
		s.publishAuthzChanged(ctx, tx, sub.TenantID)
		created = binding
		inserted = true
		return nil
	})
	created, err = db.One("role binding", created, txErr)
	if err != nil {
		return RoleBinding{}, err
	}
	if inserted {
		s.cache.invalidateTenant(sub.TenantID)
	}
	return created, nil
}

// DeleteBinding revokes one binding.
func (s *Service) DeleteBinding(ctx context.Context, appID, bindingID string) error {
	sub, err := s.requirePolicyManageWrite(ctx, appID)
	if err != nil {
		return err
	}
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := s.store.Binding(ctx, tx, sub.TenantID, appID, bindingID)
		binding, err := db.One("role binding", row, rowErr)
		if err != nil {
			return err
		}
		if _, err := s.store.DeleteBinding(ctx, tx, sub.TenantID, appID, binding.ID); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: sub.TenantID, Action: "role.binding.delete", ResourceType: "role_binding", ResourceID: binding.ID,
			Before: map[string]any{"role_id": binding.RoleID, "principal_type": binding.PrincipalType,
				"principal_id": binding.PrincipalID, "resource_type": binding.ResourceType,
				"resource_id": binding.ResourceID},
		}); err != nil {
			return err
		}
		s.publishAuthzChanged(ctx, tx, sub.TenantID)
		return nil
	})
	if _, err := db.One("role binding", RoleBinding{}, txErr); err != nil {
		return err
	}
	s.cache.invalidateTenant(sub.TenantID)
	return nil
}

// checkBindingFields validates the target of a table or view binding: the
// table must exist (once the data-model slice provides the checker) and every
// field referenced by the role must belong to that table; a view binding only
// checks that the view belongs to the tenant and the application.
func (s *Service) checkBindingFields(ctx context.Context, q db.Querier, tenantID, appID string, role Role, req RoleBinding) error {
	if req.ResourceType == BindView {
		exists, err := s.store.ViewExists(ctx, q, tenantID, appID, req.ResourceID)
		if err != nil {
			return err
		}
		if !exists {
			return errs.NotFound("view")
		}
		return nil
	}
	if req.ResourceType != BindTable {
		return nil
	}
	if s.resources != nil {
		ok, err := s.resources.Exists(ctx, q, tenantID, appID, string(BindTable), req.ResourceID)
		if err != nil {
			return err
		}
		if !ok {
			return errs.NotFound("table")
		}
	}
	fields := ReferencedFields(role.RowPredicate, role.FieldPerms)
	if len(fields) == 0 || s.fields == nil {
		return nil
	}
	missing, err := s.fields.MissingFields(ctx, q, tenantID, req.ResourceID, fields)
	if err != nil {
		return err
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
		return err
	}
	if !exists {
		return errs.NotFound(kind)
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

// requirePolicyManageWrite is requirePolicyManage plus the ownership check of
// the named application: every management write may only target an application
// of the caller's tenant. The tenant administrator scope short-circuits the
// permission decision, so without this check it could create a role for any
// app_id at all; roles.app_id has no foreign key and such a row has no tenant
// owner and no cleanup path (ticket 21, spec decision D11).
//
// Reads keep the narrower guard. Every statement they run is tenant-scoped, so
// a foreign or unknown application already answers 404 on the detail routes and
// an empty list on the collection route; promoting the collection route to 404
// would change the published isolation contract instead of closing a hole.
func (s *Service) requirePolicyManageWrite(ctx context.Context, appID string) (Subject, error) {
	sub, err := s.requirePolicyManage(ctx, appID)
	if err != nil {
		return Subject{}, err
	}
	exists, err := s.store.AppExists(ctx, s.pool, sub.TenantID, appID)
	if err != nil {
		return Subject{}, err
	}
	if !exists {
		return Subject{}, errs.NotFound("app")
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
	listed, listErr := s.store.AppIDs(ctx, s.pool, sub.TenantID, sub.UserID, sub.GroupIDs)
	ids, err := db.One("app", listed, listErr)
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// GroupBound reports whether a group still holds a role binding. The identity
// slice uses it to answer 409 group.bound when deleting a group.
func (s *Service) GroupBound(ctx context.Context, tenantID, groupID string) (bool, error) {
	counted, countErr := s.store.CountPrincipalBindings(ctx, s.pool, tenantID, PrincipalGroup, groupID)
	n, err := db.One("role binding", counted, countErr)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// GroupBoundError is the typed 409 returned when a bound group is deleted.
func GroupBoundError() error { return errGroupBound() }

// --- internals ---

// publishAuthzChanged notifies peers inside the caller's transaction. A lost
// notification costs one CacheTTL of staleness, so it is never fatal.
func (s *Service) publishAuthzChanged(ctx context.Context, tx pgx.Tx, tenantID string) {
	ev := ports.Event{Kind: events.KindAuthzChanged, TenantID: tenantID, At: s.clock.Now()}
	if err := (events.SQLPublisher{}).Publish(ctx, tx, ev); err != nil {
		s.log.WarnContext(ctx, "failed to publish authorization change", "error", err)
	}
}
