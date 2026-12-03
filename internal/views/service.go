package views

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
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
// permission trimming and the pagination, and it compiles the aggregate the
// group summary of a grouped read is built from.
//
// The page read is split into its two halves on purpose: the view read resolves
// the read scope once (PrepareScope) and then reads inside it (PageInScope), so
// the policy, the field catalogue and the row predicate of one request are
// resolved once (ticket 20c). There is deliberately no table-id page entry in
// this seam: a view read that could hand the table id down would let the page
// entry resolve the same read context a second time.
type RecordReader interface {
	PrepareScope(ctx context.Context, tableID string) (records.ReadScope, error)
	PageInScope(ctx context.Context, scope records.ReadScope, req query.Request) (query.Page, error)
	Aggregate(ctx context.Context, tableID string, req query.AggregateRequest) (query.AggregateResult, error)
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
	// Registry is the field type registry. It is required: the form config
	// validates the required flag against the same declarations the field was
	// created with (ticket 06).
	Registry *fieldtype.Registry
	// Sink receives the committed view changes of the configuration channel
	// (ticket 12). Absent in tools and in the package tests that do not need
	// the channel; SetEventSink installs it after construction because the
	// collaboration channel is built after this service.
	Sink EventSink
}

// Service is the table view service.
type Service struct {
	pool     *pgxpool.Pool
	log      *slog.Logger
	clock    clock.Clock
	ids      idgen.Generator
	auditor  ports.Auditor
	policy   *policy.Service
	config   *configsvc.Service
	records  RecordReader
	sink     EventSink
	registry *fieldtype.Registry
	// outbox carries the committed view changes to the channel off the
	// request thread (ticket 18).
	outbox viewOutbox
}

// New builds the service with production defaults for anything omitted.
//
// The three seams the request path dereferences without a fallback are
// required: the policy service, the record read pipeline and the field type
// registry. All three are constructor input and none closes a dependency
// cycle, so a missing one fails here, while the graph is assembled, instead of
// becoming a request-time 500 (ticket 39).
func New(d Deps) (*Service, error) {
	if d.Policy == nil {
		return nil, errors.New("views: the policy service is required")
	}
	if d.Records == nil {
		return nil, errors.New("views: the record read pipeline is required")
	}
	if d.Registry == nil {
		return nil, errors.New("views: a field type registry is required")
	}
	clk := clock.Or(d.Clock)
	ids := idgen.Or(d.IDs)
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	auditor := ports.NewAuditor(ports.AuditOr(d.Audit, log), clk, log)
	return &Service{
		pool: d.Pool, log: log, clock: clk, ids: ids, auditor: auditor,
		policy: d.Policy, config: d.Config, records: d.Records, sink: d.Sink,
		registry: d.Registry,
	}, nil
}

// Page is one page of a view read plus the degradations it reported and, for a
// grouped view, the group summary of the whole read scope.
type Page struct {
	// Page is the shared list envelope. The members are promoted, so the wire
	// shape stays flat (items, total while paging by offset, next_cursor while
	// another page exists) and the slice cannot drift from pagination.
	pagination.Page[records.Record]
	// Warnings reports a stored configuration member that was ignored.
	Warnings []Warning `json:"warnings,omitempty"`
	// Groups is the summary of a grouped read: one entry per group in the same
	// order as the first appearance of each group key in the page.
	Groups []Group `json:"groups,omitempty"`
	// GroupsTruncated reports that the scope has more groups than the aggregate
	// bucket limit: the summary is cut, the page is not.
	GroupsTruncated bool `json:"groups_truncated,omitempty"`
}

// viewContext is one located view with the table, the fields and the subject
// whitelist it belongs to.
type viewContext struct {
	view   View
	table  data.Table
	fields []data.Field
	// subjects is the whitelist of a restricted view; empty for the other
	// visibilities.
	subjects []Subject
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
	listed, listErr := viewsByTable(ctx, s.pool, sub.TenantID, table.ID)
	views, err := db.One("view", listed, listErr)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(views))
	for _, view := range views {
		ids = append(ids, view.ID)
	}
	whitelists, err := subjectsByViews(ctx, s.pool, sub.TenantID, ids)
	if err != nil {
		return nil, err
	}
	out := make([]View, 0, len(views))
	for _, view := range views {
		if visibleTo(view, whitelists[view.ID], sub) {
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
	listed, listErr := fieldsByTable(ctx, s.pool, table.ID)
	fields, err := db.One("field", listed, listErr)
	if err != nil {
		return View{}, err
	}
	cfg := defaultConfig(fields, s.registry)
	if in.Config != nil {
		cfg, err = applySections(Config{RowHeight: DefaultRowHeight}, in.Config)
		if err != nil {
			return View{}, err
		}
	}
	cfg, err = validateConfig(fields, viewType, cfg, s.registry)
	if err != nil {
		return View{}, err
	}

	var created View
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := lockTable(ctx, tx, sub.TenantID, table.ID)
		if _, err := db.One("view", row, rowErr); err != nil {
			return err
		}
		if s.limits() != nil {
			counted, countErr := countActiveViews(ctx, tx, table.ID)
			current, err := db.One("view", counted, countErr)
			if err != nil {
				return err
			}
			if err := s.limits().CheckAdd(sub.TenantID, configsvc.KindViews, current, 1); err != nil {
				return err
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
				return errNameConflict()
			}
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: table.TenantID, Action: "view.create", ResourceType: "view", ResourceID: view.ID,
			After: map[string]any{"table_id": table.ID, "name": view.Name, "type": string(view.Type)},
		}); err != nil {
			return err
		}
		if err := idempotency.CompleteJSONInTx(ctx, tx, 201, view); err != nil {
			return err
		}
		created = view
		return nil
	})
	created, err = db.One("view", created, txErr)
	if err != nil {
		return View{}, err
	}
	return created, nil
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
	if err := s.checkView(ctx, sub, located, policy.PermViewRead); err != nil {
		return View{}, err
	}
	if err := requireVisible(located, sub); err != nil {
		return View{}, err
	}
	return s.withWarnings(located, located.view), nil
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
	if err := s.checkView(ctx, sub, located, policy.PermViewManage); err != nil {
		return View{}, err
	}
	if err := requireVisible(located, sub); err != nil {
		return View{}, err
	}
	var name string
	if patch.Name != nil {
		if name, err = normalizeViewName(*patch.Name); err != nil {
			return View{}, err
		}
	}

	var updated View
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		tableRow, tableErr := lockTable(ctx, tx, sub.TenantID, located.table.ID)
		if _, err := db.One("view", tableRow, tableErr); err != nil {
			return err
		}
		row, rowErr := viewByIDForUpdate(ctx, tx, sub.TenantID, viewID)
		current, err := db.One("view", row, rowErr)
		if err != nil {
			return err
		}
		if patch.Version != nil && *patch.Version != current.Version {
			return errVersionConflict(current.Version, *patch.Version)
		}
		// The audit row records the change, so the stored state is captured
		// before the transaction replaces it (F-VEW-007).
		beforeName, beforeVersion := current.Name, current.Version
		beforeSections := configSections(current.Config)
		cfg := current.Config
		if patch.Config != nil {
			cfg, err = applySections(current.Config, patch.Config)
			if err != nil {
				return err
			}
			listed, listErr := fieldsByTable(ctx, tx, current.TableID)
			fields, err := db.One("field", listed, listErr)
			if err != nil {
				return err
			}
			cfg, err = validateConfig(fields, current.Type, cfg, s.registry)
			if err != nil {
				return err
			}
		}
		beforeConfig, afterConfig := diffConfigSections(beforeSections, configSections(cfg))
		current.Config = cfg
		if patch.Name != nil {
			current.Name = name
		}
		current.Version++
		current.UpdatedAt = s.now()
		if err := updateViewRow(ctx, tx, current); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "views_table_name_key" {
				return errNameConflict()
			}
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: current.TenantID, Action: "view.update", ResourceType: "view", ResourceID: current.ID,
			Before: viewAuditState(current.TableID, beforeName, beforeVersion, beforeConfig),
			After:  viewAuditState(current.TableID, current.Name, current.Version, afterConfig),
		}); err != nil {
			return err
		}
		updated = current
		return nil
	})
	updated, err = db.One("view", updated, txErr)
	if err != nil {
		return View{}, err
	}
	// The broadcast describes the committed state, not the request: the new
	// version and the whole stored configuration (ticket 12, D2.9).
	located.view = updated
	s.publishView(ctx, s.viewEvent(EventViewOp, located, reqctx.UserID(ctx)))
	return s.withWarnings(located, updated), nil
}

// configSections renders one configuration as the section map the audit diff
// compares. The names are the ones applySections accepts, and each entry is
// present exactly when its omitempty tag would store it, so the diff sees the
// same sections a stored configuration shows.
func configSections(cfg Config) map[string]any {
	sections := make(map[string]any, 9)
	if len(cfg.Filter) > 0 {
		sections["filter"] = cfg.Filter
	}
	if len(cfg.Sort) > 0 {
		sections["sort"] = cfg.Sort
	}
	if len(cfg.Group) > 0 {
		sections["group"] = cfg.Group
	}
	if len(cfg.Fields) > 0 {
		sections["fields"] = cfg.Fields
	}
	// row_height carries no omitempty: every stored configuration names one.
	sections["row_height"] = cfg.RowHeight
	if cfg.DateField != "" {
		sections["date_field"] = cfg.DateField
	}
	if cfg.StartField != "" {
		sections["start_field"] = cfg.StartField
	}
	if cfg.EndField != "" {
		sections["end_field"] = cfg.EndField
	}
	if len(cfg.Form) > 0 {
		sections["form"] = cfg.Form
	}
	return sections
}

// diffConfigSections divides the changed sections into the before and after
// halves of one audit row. A section equal on both sides is absent, so the row
// records the configuration diff instead of dumping the stored configuration.
// Each side keeps only the sections it actually had: a section the write
// created appears on the after side only, a section it cleared on the before
// side only.
func diffConfigSections(before, after map[string]any) (map[string]any, map[string]any) {
	beforeChanged := make(map[string]any)
	afterChanged := make(map[string]any)
	for section, value := range after {
		stored, existed := before[section]
		if existed && reflect.DeepEqual(stored, value) {
			continue
		}
		if existed {
			beforeChanged[section] = stored
		}
		afterChanged[section] = value
	}
	for section, value := range before {
		if _, kept := after[section]; kept {
			continue
		}
		beforeChanged[section] = value
	}
	return beforeChanged, afterChanged
}

// viewAuditState is one side of a view.update audit row: the identity of the
// view and the configuration sections the write changed, with the value that
// side held (F-VEW-007: the audit records the前后配置差异).
func viewAuditState(tableID, name string, version int, sections map[string]any) map[string]any {
	state := map[string]any{"table_id": tableID, "name": name, "version": version}
	for section, value := range sections {
		state[section] = value
	}
	return state
}

// withWarnings resolves the degradations of one stored configuration against
// the active fields of its table, so the view detail and the view update answer
// with the same warnings the record read reports (spec D2.9).
func (s *Service) withWarnings(located viewContext, view View) View {
	view.Warnings = EffectiveRead(located.fields, view.Type, view.Config, s.registry).Warnings
	return view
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
	if err := s.checkView(ctx, sub, located, policy.PermViewManage); err != nil {
		return err
	}
	if err := requireVisible(located, sub); err != nil {
		return err
	}
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		tableRow, tableErr := lockTable(ctx, tx, sub.TenantID, located.table.ID)
		if _, err := db.One("view", tableRow, tableErr); err != nil {
			return err
		}
		row, rowErr := viewByIDForUpdate(ctx, tx, sub.TenantID, viewID)
		current, err := db.One("view", row, rowErr)
		if err != nil {
			return err
		}
		counted, countErr := countActiveViews(ctx, tx, current.TableID)
		total, err := db.One("view", counted, countErr)
		if err != nil {
			return err
		}
		if total <= 1 {
			return errLastView()
		}
		now := s.now()
		if err := softDeleteView(ctx, tx, sub.TenantID, current.ID, now); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: current.TenantID, Action: "view.delete", ResourceType: "view", ResourceID: current.ID,
			After: map[string]any{"table_id": current.TableID, "name": current.Name},
		}); err != nil {
			return err
		}
		return nil
	})
	if _, err := db.One("view", View{}, txErr); err != nil {
		return err
	}
	// A deleted view keeps the version it had; the frame only tells the clients
	// that their copy is gone (D2.9).
	s.publishView(ctx, s.viewEvent(EventViewDeleted, located, reqctx.UserID(ctx)))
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
	if err := s.checkView(ctx, sub, located, policy.PermViewManage); err != nil {
		return View{}, err
	}
	if err := requireVisible(located, sub); err != nil {
		return View{}, err
	}
	cfg, err := cloneConfig(located.view.Config)
	if err != nil {
		return View{}, errs.Internal(err)
	}

	var copied View
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		tableRow, tableErr := lockTable(ctx, tx, sub.TenantID, located.table.ID)
		if _, err := db.One("view", tableRow, tableErr); err != nil {
			return err
		}
		taken := func(candidate string) bool {
			used, err := viewNameTaken(ctx, tx, located.table.ID, candidate, "")
			return err != nil || used
		}
		name := copyName(located.view.Name, taken)
		if s.limits() != nil {
			counted, countErr := countActiveViews(ctx, tx, located.table.ID)
			current, err := db.One("view", counted, countErr)
			if err != nil {
				return err
			}
			if err := s.limits().CheckAdd(sub.TenantID, configsvc.KindViews, current, 1); err != nil {
				return err
			}
		}
		now := s.now()
		view := View{
			ID: s.ids.New(), TenantID: located.view.TenantID, TableID: located.view.TableID,
			Name: name, Type: located.view.Type, Visibility: located.view.Visibility,
			CreatedBy: actorID(ctx), Config: cfg, Version: 1, CreatedAt: now, UpdatedAt: now,
		}
		if err := insertView(ctx, tx, view); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "views_table_name_key" {
				return errNameConflict()
			}
			return err
		}
		// A restricted copy keeps the whitelist of its source, so the copy is
		// never a restricted view nobody may see.
		if err := replaceViewSubjects(ctx, tx, view.ID, located.subjects, now); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: view.TenantID, Action: "view.create", ResourceType: "view", ResourceID: view.ID,
			After: map[string]any{"table_id": view.TableID, "name": view.Name, "type": string(view.Type)},
		}); err != nil {
			return err
		}
		copied = view
		return nil
	})
	copied, err = db.One("view", copied, txErr)
	if err != nil {
		return View{}, err
	}
	return copied, nil
}

// Records reads one page of the records a view shows (F-VEW-005).
func (s *Service) Records(ctx context.Context, viewID string, form pagination.Form) (Page, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return Page{}, err
	}
	located, err := s.load(ctx, sub.TenantID, viewID)
	if err != nil {
		return Page{}, err
	}
	if err := s.checkView(ctx, sub, located, policy.PermViewRead); err != nil {
		return Page{}, err
	}
	if err := requireVisible(located, sub); err != nil {
		return Page{}, err
	}
	return s.readPage(ctx, located, form)
}

// readPage is the record read shared by the view endpoint and the share-token
// endpoint. It takes the resolved pagination form and returns the shared page
// envelope plus the view members. The record pipeline applies the record
// action, the row predicate, the field trimming and the pagination of the
// caller, so a share token can never widen what the caller may read.
func (s *Service) readPage(ctx context.Context, located viewContext, form pagination.Form) (Page, error) {
	plan := EffectiveRead(located.fields, located.view.Type, located.view.Config, s.registry)
	// A whitelist entry whose principal was deleted degrades the view to its
	// surviving audience; the read keeps working and reports what to repair.
	whitelistWarnings, err := s.subjectWarnings(ctx, located)
	if err != nil {
		return Page{}, err
	}
	plan.Warnings = append(plan.Warnings, whitelistWarnings...)
	if len(plan.Group) > 0 && form.Cursor != "" {
		// A grouped read is offset-only: the keyset tuple would have to carry the
		// group dimensions, and the summary describes the whole scope, so a cursor
		// would promise a continuation the response cannot honour.
		return Page{}, pagination.CursorUnsupported("cursor")
	}
	request := query.Request{
		Filter: plan.Filter, Sort: plan.Sort, Mask: plan.Mask,
		Limit: form.Limit, Offset: form.Offset, Cursor: form.Cursor,
	}
	if len(plan.Group) > 0 {
		request.GroupOrder = groupFieldIDs(plan.Group)
	}
	// The read scope is resolved once, here, and the page entry reads inside it:
	// the policy, the field catalogue and the row predicate are the expensive
	// half of this request, so resolving them again inside the page entry would
	// repeat the same work (ticket 20c).
	scope, err := s.records.PrepareScope(ctx, located.table.ID)
	if err != nil {
		return Page{}, err
	}
	page, err := s.records.PageInScope(ctx, scope, request)
	if err != nil {
		return Page{}, err
	}
	out := Page{
		Page:     pagination.NewBothPage(page.Items, page.Total, page.NextCursor),
		Warnings: plan.Warnings,
	}
	if len(plan.Group) == 0 {
		return out, nil
	}
	// The summary is compiled by the same aggregate entry as the items' scope:
	// same filter, same row predicate, same field readability, same bucket cap.
	groups, truncated, err := s.groupSummary(ctx, located.table.ID, plan.Filter, plan.Group)
	if err != nil {
		return Page{}, err
	}
	out.Groups = groups
	out.GroupsTruncated = truncated
	return out, nil
}

// --- helpers ---

func (s *Service) subject(ctx context.Context) (policy.Subject, error) {
	return s.policy.SubjectFrom(ctx)
}

// tableOf loads one active table of the tenant or reports it as missing.
func (s *Service) tableOf(ctx context.Context, tenantID, tableID string) (data.Table, error) {
	row, rowErr := tableByID(ctx, s.pool, tenantID, tableID)
	return db.One("table", row, rowErr)
}

// load locates a view, its table and the active fields of that table.
func (s *Service) load(ctx context.Context, tenantID, viewID string) (viewContext, error) {
	row, rowErr := viewByID(ctx, s.pool, tenantID, viewID)
	view, err := db.One("view", row, rowErr)
	if err != nil {
		return viewContext{}, err
	}
	tableRow, tableErr := tableByID(ctx, s.pool, tenantID, view.TableID)
	table, err := db.One("view", tableRow, tableErr)
	if err != nil {
		return viewContext{}, err
	}
	listed, listErr := fieldsByTable(ctx, s.pool, table.ID)
	fields, err := db.One("field", listed, listErr)
	if err != nil {
		return viewContext{}, err
	}
	subjects, err := subjectsByView(ctx, s.pool, tenantID, view.ID)
	if err != nil {
		return viewContext{}, err
	}
	return viewContext{view: view, table: table, fields: fields, subjects: subjects}, nil
}

// check answers one authorization question for a table-level view action: a
// caller listing the views of a table or creating one has no view yet. The
// resource carries the table and no view id, so a view-level binding never
// applies to it.
func (s *Service) check(ctx context.Context, sub policy.Subject, table data.Table, perm policy.Permission) error {
	return s.decide(ctx, sub, policy.Resource{
		Type: policy.ResourceView, ID: table.ID, TenantID: table.TenantID,
		AppID: table.AppID, TableID: table.ID,
	}, perm)
}

// checkView answers one authorization question for one view. The resource id is
// the view id, not the table id (D2.6): a view-level binding covers exactly this
// view while app and table bindings still apply through their own levels.
func (s *Service) checkView(ctx context.Context, sub policy.Subject, located viewContext, perm policy.Permission) error {
	return s.decide(ctx, sub, policy.Resource{
		Type: policy.ResourceView, ID: located.view.ID, TenantID: located.table.TenantID,
		AppID: located.table.AppID, TableID: located.table.ID, ViewID: located.view.ID,
	}, perm)
}

func (s *Service) decide(ctx context.Context, sub policy.Subject, res policy.Resource, perm policy.Permission) error {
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

// visibleTo reports whether a caller may see a view: a personal view is only
// visible to its creator, a restricted view to its creator and the subjects of
// its whitelist, a public view to every caller that may read views of the
// table. A stored whitelist never changes the personal rule (D2.5). The rule
// itself is visibleToAudience, so a read and a published frame answer the same
// question from the same data.
func visibleTo(view View, subjects []Subject, sub policy.Subject) bool {
	return visibleToAudience(audienceOf(viewContext{view: view, subjects: subjects}), sub)
}

// subjectWarnings reports the whitelist entries of a restricted view whose
// principal no longer exists (D2.9). The view keeps serving its surviving
// audience: a deleted group simply matches nobody, so the view degrades to its
// creator and to the entries that still exist instead of failing the read.
func (s *Service) subjectWarnings(ctx context.Context, located viewContext) ([]Warning, error) {
	if located.view.Visibility != VisibilityRestricted {
		return nil, nil
	}
	var out []Warning
	for _, subject := range located.subjects {
		exists, err := subjectExists(ctx, s.pool, located.view.TenantID, subject.Type, subject.ID)
		if err != nil {
			return nil, err
		}
		if exists {
			continue
		}
		out = append(out, Warning{
			Field: subject.ID, Code: WarningSubjectDeleted,
			Message: "the shared " + string(subject.Type) +
				" no longer exists; the view degrades to its creator and its surviving subjects",
		})
	}
	return out, nil
}

// requireVisible turns a hidden view into the error of its visibility: a
// restricted view answers 403 view.forbidden (the caller may read views of the
// table), a personal view of someone else stays a 404 so it never leaks.
func requireVisible(located viewContext, sub policy.Subject) error {
	if visibleTo(located.view, located.subjects, sub) {
		return nil
	}
	if located.view.Visibility == VisibilityRestricted {
		return errViewForbidden()
	}
	return errResourceNotFound("view")
}

// actorID is the authenticated user as the creator of a new view.
func actorID(ctx context.Context) *string {
	id := reqctx.UserID(ctx)
	if id == "" {
		return nil
	}
	return &id
}

// parseType accepts the five product view types (D2.1) and names the refused
// ones.
func parseType(raw string) (Type, error) {
	viewType := Type(raw)
	switch viewType {
	case "":
		return "", errValidation("type is required",
			[]map[string]any{errFieldDiagnostic("type", "type is required")})
	case TypeGrid, TypeKanban, TypeCalendar, TypeGantt, TypeForm:
		return viewType, nil
	default:
		return "", errViewTypeUnsupported(raw)
	}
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
