package views

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RecordReader is the read pipeline seam the view records endpoint reuses: the
// query service already applies the record action, the row predicate, the field
// permission trimming and the pagination.
type RecordReader interface {
	Page(ctx context.Context, tableID string, req query.Request) (query.Page, error)
}

// Deps is the composition input of the view service.
type Deps struct {
	Pool *pgxpool.Pool
	// Log, Clock and IDs are injectable for deterministic replay.
	Log   *slog.Logger
	Clock clock.Clock
	IDs   idgen.Generator
	// Audit receives the view events inside the business transaction.
	Audit ports.AuditSink
	// Policy is the single authorization layer; view actions are inherited
	// from the application and table bindings (M1 has no view bindings).
	Policy *policy.Service
	// Config supplies limit.view_count.
	Config *configsvc.Service
	// Records is the read pipeline of ticket 08.
	Records RecordReader
}

// Service is the table view service.
type Service struct {
	pool    *pgxpool.Pool
	log     *slog.Logger
	clock   clock.Clock
	ids     idgen.Generator
	audit   ports.AuditSink
	policy  *policy.Service
	config  *configsvc.Service
	records RecordReader
}

// New builds the service with production defaults for anything omitted.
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
		pool: d.Pool, log: log, clock: clk, ids: ids, audit: audit,
		policy: d.Policy, config: d.Config, records: d.Records,
	}
}

// Page is one page of a view read plus the degradations it reported.
type Page struct {
	Items      []records.Record
	Total      *int
	NextCursor string
	Warnings   []Warning
}

// viewContext is one located view with the table and fields it belongs to.
type viewContext struct {
	view   View
	table  data.Table
	fields []data.Field
}

// List lists the views of a table the caller may see: the public views and the
// personal views of the caller.
func (s *Service) List(ctx context.Context, tableID string) ([]View, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return nil, err
	}
	table, err := s.tableOf(ctx, sub.TenantID, tableID)
	if err != nil {
		return nil, err
	}
	if err := s.check(ctx, sub, table, policy.PermViewRead); err != nil {
		return nil, err
	}
	views, err := viewsByTable(ctx, s.pool, sub.TenantID, table.ID)
	if err != nil {
		return nil, errs.Internal(err)
	}
	out := make([]View, 0, len(views))
	for _, view := range views {
		if visibleTo(view, sub.UserID) {
			out = append(out, view)
		}
	}
	return out, nil
}

// Create creates one view of a table (F-VEW-001).
func (s *Service) Create(ctx context.Context, tableID string, in Input) (View, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return View{}, err
	}
	table, err := s.tableOf(ctx, sub.TenantID, tableID)
	if err != nil {
		return View{}, err
	}
	if err := s.check(ctx, sub, table, policy.PermViewManage); err != nil {
		return View{}, err
	}
	name, err := normalizeViewName(in.Name)
	if err != nil {
		return View{}, err
	}
	viewType, err := parseType(in.Type)
	if err != nil {
		return View{}, err
	}
	visibility, err := parseVisibility(in.Visibility)
	if err != nil {
		return View{}, err
	}
	fields, err := fieldsByTable(ctx, s.pool, table.ID)
	if err != nil {
		return View{}, errs.Internal(err)
	}
	cfg := defaultConfig(fields)
	if in.Config != nil {
		cfg, err = applySections(Config{RowHeight: DefaultRowHeight}, in.Config)
		if err != nil {
			return View{}, err
		}
	}
	cfg, err = validateConfig(fields, cfg)
	if err != nil {
		return View{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return View{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockTable(ctx, tx, sub.TenantID, table.ID); err != nil {
		return View{}, locateError(err)
	}
	if s.limits() != nil {
		current, err := countActiveViews(ctx, tx, table.ID)
		if err != nil {
			return View{}, errs.Internal(err)
		}
		if err := s.limits().CheckAdd(sub.TenantID, configsvc.KindViews, current, 1); err != nil {
			return View{}, err
		}
	}
	now := s.now()
	view := View{
		ID: s.ids.New(), TenantID: table.TenantID, TableID: table.ID, Name: name,
		Type: viewType, Visibility: visibility, CreatedBy: actorID(ctx), Config: cfg,
		Version: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := insertView(ctx, tx, view); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "views_table_name_key" {
			return View{}, errNameConflict()
		}
		return View{}, errs.Internal(err)
	}
	if err := s.auditEvent(ctx, tx, ports.AuditEvent{
		TenantID: table.TenantID, Action: "view.create", ResourceType: "view", ResourceID: view.ID,
		After: map[string]any{"table_id": table.ID, "name": view.Name, "type": string(view.Type)},
	}); err != nil {
		return View{}, err
	}
	if err := s.completeIdempotency(ctx, tx, 201, view); err != nil {
		return View{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return View{}, errs.Internal(err)
	}
	return view, nil
}

// Get returns one view the caller may read.
func (s *Service) Get(ctx context.Context, viewID string) (View, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return View{}, err
	}
	located, err := s.load(ctx, sub.TenantID, viewID)
	if err != nil {
		return View{}, err
	}
	if err := s.check(ctx, sub, located.table, policy.PermViewRead); err != nil {
		return View{}, err
	}
	if !visibleTo(located.view, sub.UserID) {
		return View{}, errResourceNotFound("view")
	}
	return located.view, nil
}

// Update changes the name and/or the present configuration sections of a view.
// A supplied version that does not match the stored one is refused, an absent
// one applies to the current state.
func (s *Service) Update(ctx context.Context, viewID string, patch Patch) (View, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return View{}, err
	}
	located, err := s.load(ctx, sub.TenantID, viewID)
	if err != nil {
		return View{}, err
	}
	if err := s.check(ctx, sub, located.table, policy.PermViewManage); err != nil {
		return View{}, err
	}
	if !visibleTo(located.view, sub.UserID) {
		return View{}, errResourceNotFound("view")
	}
	var name string
	if patch.Name != nil {
		if name, err = normalizeViewName(*patch.Name); err != nil {
			return View{}, err
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return View{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockTable(ctx, tx, sub.TenantID, located.table.ID); err != nil {
		return View{}, locateError(err)
	}
	current, err := viewByIDForUpdate(ctx, tx, sub.TenantID, viewID)
	if err != nil {
		return View{}, locateError(err)
	}
	if patch.Version != nil && *patch.Version != current.Version {
		return View{}, errVersionConflict(current.Version, *patch.Version)
	}
	cfg := current.Config
	if patch.Config != nil {
		cfg, err = applySections(current.Config, patch.Config)
		if err != nil {
			return View{}, err
		}
		fields, err := fieldsByTable(ctx, tx, current.TableID)
		if err != nil {
			return View{}, errs.Internal(err)
		}
		cfg, err = validateConfig(fields, cfg)
		if err != nil {
			return View{}, err
		}
	}
	current.Config = cfg
	if patch.Name != nil {
		current.Name = name
	}
	current.Version++
	current.UpdatedAt = s.now()
	if err := updateViewRow(ctx, tx, current); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "views_table_name_key" {
			return View{}, errNameConflict()
		}
		return View{}, errs.Internal(err)
	}
	if err := s.auditEvent(ctx, tx, ports.AuditEvent{
		TenantID: current.TenantID, Action: "view.update", ResourceType: "view", ResourceID: current.ID,
		After: map[string]any{"table_id": current.TableID, "name": current.Name},
	}); err != nil {
		return View{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return View{}, errs.Internal(err)
	}
	return current, nil
}

// Delete soft deletes one view, keeping at least one active view per table.
func (s *Service) Delete(ctx context.Context, viewID string) error {
	sub, err := s.subject(ctx)
	if err != nil {
		return err
	}
	located, err := s.load(ctx, sub.TenantID, viewID)
	if err != nil {
		return err
	}
	if err := s.check(ctx, sub, located.table, policy.PermViewManage); err != nil {
		return err
	}
	if !visibleTo(located.view, sub.UserID) {
		return errResourceNotFound("view")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockTable(ctx, tx, sub.TenantID, located.table.ID); err != nil {
		return locateError(err)
	}
	current, err := viewByIDForUpdate(ctx, tx, sub.TenantID, viewID)
	if err != nil {
		return locateError(err)
	}
	total, err := countActiveViews(ctx, tx, current.TableID)
	if err != nil {
		return errs.Internal(err)
	}
	if total <= 1 {
		return errLastView()
	}
	now := s.now()
	if err := softDeleteView(ctx, tx, sub.TenantID, current.ID, now); err != nil {
		return errs.Internal(err)
	}
	if err := s.auditEvent(ctx, tx, ports.AuditEvent{
		TenantID: current.TenantID, Action: "view.delete", ResourceType: "view", ResourceID: current.ID,
		After: map[string]any{"table_id": current.TableID, "name": current.Name},
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return errs.Internal(err)
	}
	return nil
}

// Duplicate copies a view into an independent configuration with a unique name
// carrying the copy suffix (F-VEW-004).
func (s *Service) Duplicate(ctx context.Context, viewID string) (View, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return View{}, err
	}
	located, err := s.load(ctx, sub.TenantID, viewID)
	if err != nil {
		return View{}, err
	}
	if err := s.check(ctx, sub, located.table, policy.PermViewManage); err != nil {
		return View{}, err
	}
	if !visibleTo(located.view, sub.UserID) {
		return View{}, errResourceNotFound("view")
	}
	cfg, err := cloneConfig(located.view.Config)
	if err != nil {
		return View{}, errs.Internal(err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return View{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := lockTable(ctx, tx, sub.TenantID, located.table.ID); err != nil {
		return View{}, locateError(err)
	}
	taken := func(candidate string) bool {
		used, err := viewNameTaken(ctx, tx, located.table.ID, candidate, "")
		return err != nil || used
	}
	name := copyName(located.view.Name, taken)
	if s.limits() != nil {
		current, err := countActiveViews(ctx, tx, located.table.ID)
		if err != nil {
			return View{}, errs.Internal(err)
		}
		if err := s.limits().CheckAdd(sub.TenantID, configsvc.KindViews, current, 1); err != nil {
			return View{}, err
		}
	}
	now := s.now()
	copied := View{
		ID: s.ids.New(), TenantID: located.view.TenantID, TableID: located.view.TableID,
		Name: name, Type: located.view.Type, Visibility: located.view.Visibility,
		CreatedBy: actorID(ctx), Config: cfg, Version: 1, CreatedAt: now, UpdatedAt: now,
	}
	if err := insertView(ctx, tx, copied); err != nil {
		if constraint, ok := db.UniqueViolation(err); ok && constraint == "views_table_name_key" {
			return View{}, errNameConflict()
		}
		return View{}, errs.Internal(err)
	}
	if err := s.auditEvent(ctx, tx, ports.AuditEvent{
		TenantID: copied.TenantID, Action: "view.create", ResourceType: "view", ResourceID: copied.ID,
		After: map[string]any{"table_id": copied.TableID, "name": copied.Name, "type": string(copied.Type)},
	}); err != nil {
		return View{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return View{}, errs.Internal(err)
	}
	return copied, nil
}

// Records reads one page of the records a view shows (F-VEW-005).
func (s *Service) Records(ctx context.Context, viewID string, params PageParams) (Page, error) {
	if s.records == nil {
		return Page{}, errs.Internal(errors.New("views: the record read pipeline is not configured"))
	}
	sub, err := s.subject(ctx)
	if err != nil {
		return Page{}, err
	}
	located, err := s.load(ctx, sub.TenantID, viewID)
	if err != nil {
		return Page{}, err
	}
	if err := s.check(ctx, sub, located.table, policy.PermViewRead); err != nil {
		return Page{}, err
	}
	if !visibleTo(located.view, sub.UserID) {
		return Page{}, errResourceNotFound("view")
	}
	filter, sort, mask, warnings := effectiveRead(located.fields, located.view.Config)
	page, err := s.records.Page(ctx, located.table.ID, query.Request{
		Filter: filter, Sort: sort, Mask: mask,
		Limit: params.Limit, Offset: params.Offset, Cursor: params.Cursor,
	})
	if err != nil {
		return Page{}, err
	}
	return Page{Items: page.Items, Total: page.Total, NextCursor: page.NextCursor, Warnings: warnings}, nil
}

// --- helpers ---

func (s *Service) subject(ctx context.Context) (policy.Subject, error) {
	if s.policy == nil {
		return policy.Subject{}, errs.Internal(errors.New("views: the policy service is not configured"))
	}
	return s.policy.SubjectFrom(ctx)
}

// tableOf loads one active table of the tenant or reports it as missing.
func (s *Service) tableOf(ctx context.Context, tenantID, tableID string) (data.Table, error) {
	table, err := tableByID(ctx, s.pool, tenantID, tableID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return data.Table{}, errResourceNotFound("table")
		}
		if _, ok := errs.As(err); ok {
			return data.Table{}, err
		}
		return data.Table{}, errs.Internal(err)
	}
	return table, nil
}

// load locates a view, its table and the active fields of that table.
func (s *Service) load(ctx context.Context, tenantID, viewID string) (viewContext, error) {
	view, err := viewByID(ctx, s.pool, tenantID, viewID)
	if err != nil {
		return viewContext{}, locateError(err)
	}
	table, err := tableByID(ctx, s.pool, tenantID, view.TableID)
	if err != nil {
		return viewContext{}, locateError(err)
	}
	fields, err := fieldsByTable(ctx, s.pool, table.ID)
	if err != nil {
		return viewContext{}, errs.Internal(err)
	}
	return viewContext{view: view, table: table, fields: fields}, nil
}

// check answers one authorization question for a view action on a table. The
// view resource carries the table so the table-level bindings apply; M1 has no
// view-level binding.
func (s *Service) check(ctx context.Context, sub policy.Subject, table data.Table, perm policy.Permission) error {
	res := policy.Resource{
		Type: policy.ResourceView, ID: table.ID, TenantID: table.TenantID,
		AppID: table.AppID, TableID: table.ID,
	}
	decision, err := s.policy.Decide(ctx, sub, res, perm)
	if err != nil {
		return err
	}
	if !decision.Allowed {
		return policy.ErrorFor(decision)
	}
	return nil
}

func (s *Service) limits() *configsvc.Limits {
	if s.config == nil {
		return nil
	}
	return s.config.Limits()
}

func (s *Service) now() time.Time { return s.clock.Now().UTC() }

// auditEvent appends one view audit row inside the caller's transaction: a
// rejected audit write aborts the view change.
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
		s.log.ErrorContext(ctx, "audit sink rejected event", "action", ev.Action, "error", err)
		return errs.Internal(err)
	}
	return nil
}

// completeIdempotency stores the creation response inside the caller's
// transaction so a crash after commit cannot create a second view.
func (s *Service) completeIdempotency(ctx context.Context, tx pgx.Tx, status int, payload any) error {
	if reqctx.Idem(ctx) == nil {
		return nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return errs.Internal(err)
	}
	if err := idempotency.CompleteInTx(ctx, tx, status, body); err != nil {
		return errs.Internal(err)
	}
	return nil
}

// locateError maps a missing row onto the canonical 404 and keeps typed errors.
func locateError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return errResourceNotFound("view")
	}
	if _, ok := errs.As(err); ok {
		return err
	}
	return errs.Internal(err)
}

// visibleTo reports whether a caller may see a view: a personal view is only
// visible to its creator.
func visibleTo(view View, userID string) bool {
	if view.Visibility != VisibilityPersonal {
		return true
	}
	return view.CreatedBy != nil && *view.CreatedBy == userID
}

// actorID is the authenticated user as the creator of a new view.
func actorID(ctx context.Context) *string {
	id := reqctx.UserID(ctx)
	if id == "" {
		return nil
	}
	return &id
}

// parseType accepts the M1 view type and names the refused ones.
func parseType(raw string) (Type, error) {
	viewType := Type(raw)
	if viewType == "" {
		return "", errValidation("type is required",
			[]map[string]any{errFieldDiagnostic("type", "type is required")})
	}
	if viewType != TypeGrid {
		return "", errViewTypeUnsupported(raw)
	}
	return viewType, nil
}

// parseVisibility accepts public and personal; the default is public.
func parseVisibility(raw string) (Visibility, error) {
	visibility := Visibility(raw)
	switch visibility {
	case "":
		return VisibilityPublic, nil
	case VisibilityPublic, VisibilityPersonal:
		return visibility, nil
	default:
		return "", errVisibilityUnsupported(raw)
	}
}

// cloneConfig deep copies a stored configuration so a duplicated view never
// shares a map or a slice with its source.
func cloneConfig(cfg Config) (Config, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return Config{}, err
	}
	var out Config
	if err := json.Unmarshal(raw, &out); err != nil {
		return Config{}, err
	}
	return out, nil
}
