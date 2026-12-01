package testutil

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/bitnp/onp-backend/internal/views"
)

// Seed is one seed session. The lazy default tenant is cached for this
// session only: calling Seed again starts from an empty scope, so tests stay
// isolated from each other. The default tenant of this seed session is the
// one Tenant returns first.
type Seed struct {
	stack  *Stack
	t      testing.TB
	tenant *TenantRef
}

// Seed starts a new seed session.
func (s *Stack) Seed() *Seed {
	s.t.Helper()
	return &Seed{stack: s, t: s.t}
}

// Tenant returns the default tenant of this seed session, creating it on the
// first call. The result is cached on the session.
func (d *Seed) Tenant() *TenantRef {
	d.t.Helper()
	if d.tenant == nil {
		d.tenant = d.NewTenant()
	}
	return d.tenant
}

// NewTenant creates a tenant and its first administrator through the identity
// service, so the seed exercises the production write path.
func (d *Seed) NewTenant() *TenantRef {
	d.t.Helper()
	stack := d.stack
	name := stack.nextName("tenant")
	username := stack.nextName("user")
	tenant, err := stack.Runtime.Identity.CreateTenant(context.Background(), platformAdminActor(), identity.CreateTenantRequest{
		Name:          name,
		AdminUsername: username,
		AdminEmail:    username + "@example.test",
		AdminPassword: DefaultPassword,
	}, nil)
	if err != nil {
		d.t.Fatalf("seed tenant %q: %v", name, err)
	}
	users, _, err := stack.Runtime.Identity.ListUsers(tenantAdminContext(tenant.ID), tenantAdminActor(tenant.ID), 10, 0)
	if err != nil {
		d.t.Fatalf("seed tenant %q: load administrator: %v", name, err)
	}
	adminID := ""
	for _, user := range users {
		if user.Username == identity.NormalizeUsername(username) {
			adminID = user.ID
			break
		}
	}
	if adminID == "" {
		d.t.Fatalf("seed tenant %q: administrator %q not found", name, username)
	}
	return &TenantRef{seed: d, TenantID: tenant.ID, UserID: adminID}
}

// TenantRef is one seeded tenant and its first administrator. The application
// of the lazy chain belongs to this tenant; use NewApp to create another one.
type TenantRef struct {
	TenantID string
	UserID   string

	seed *Seed
	app  *AppRef
}

// App returns the default app of this tenant, creating it on the first call.
// The result is cached on the ref.
func (r *TenantRef) App() *AppRef {
	r.t().Helper()
	if r.app == nil {
		r.app = r.NewApp()
	}
	return r.app
}

// NewApp creates an application together with the default table, fields and
// owner binding the production path installs.
func (r *TenantRef) NewApp() *AppRef {
	r.t().Helper()
	name := r.seed.stack.nextName("app")
	app, err := r.seed.stack.Runtime.Data.CreateApp(r.ctx(), data.AppInput{Name: name})
	if err != nil {
		r.t().Fatalf("seed app %q: %v", name, err)
	}
	return &AppRef{AppID: app.ID, tenant: r}
}

func (r *TenantRef) t() testing.TB { return r.seed.t }

// ctx is the service context of the seeded tenant administrator.
func (r *TenantRef) ctx() context.Context {
	ctx := reqctx.WithTenantID(context.Background(), r.TenantID)
	return reqctx.WithUserID(ctx, r.UserID)
}

// AppRef is one seeded application.
type AppRef struct {
	AppID string

	tenant *TenantRef
}

func (r *AppRef) t() testing.TB { return r.tenant.t() }

func (r *AppRef) ctx() context.Context { return r.tenant.ctx() }

// platformAdminActor is the scope-only actor the seed uses for tenant
// creation: the identity service authorizes the scope, not a stored account.
func platformAdminActor() identity.Actor {
	return identity.Actor{UserID: "seed-platform-admin", Scopes: []string{identity.ScopePlatformAdmin}}
}

func tenantAdminContext(tenantID string) context.Context {
	ctx := reqctx.WithTenantID(context.Background(), tenantID)
	return reqctx.WithUserID(ctx, "seed-tenant-admin")
}

// tenantAdminActor is the scope-only tenant administrator the seed uses to
// read back what the identity service created.
func tenantAdminActor(tenantID string) identity.Actor {
	return identity.Actor{UserID: "seed-tenant-admin", TenantID: tenantID, Scopes: []string{identity.ScopeTenantAdmin}}
}

// nextName returns a fresh unique name for one seeded resource.
func (s *Stack) nextName(kind string) string {
	return fmt.Sprintf("%s-%d", kind, s.next.Add(1))
}

// FieldSpec describes one field of a table the builder creates. A zero Type
// defaults to text, like the production field endpoint.
type FieldSpec struct {
	Name        string
	Type        fieldtype.Type
	Description *string
	Required    bool
	Unique      bool
	Options     []fieldtype.Option
	Property    map[string]any
}

func (s FieldSpec) input() data.FieldInput {
	typ := s.Type
	if typ == "" {
		typ = fieldtype.Text
	}
	return data.FieldInput{
		Name: s.Name, Type: typ, Description: s.Description,
		Required: s.Required, Unique: s.Unique, Options: s.Options, Property: s.Property,
	}
}

// Table records a table that TableID, View or Record will create with the
// production defaults (the primary field plus the four system fields) followed
// by extra. The builder default field set is empty, so Table and NewTable
// differ only in intent, not in behaviour: Table reads as "defaults plus
// extra", NewTable as "exactly these fields". One implementation kept in
// NewTable.
func (r *AppRef) Table(extra ...FieldSpec) *TableRef {
	r.t().Helper()
	return r.NewTable(extra...)
}

// NewTable records a table whose field set is fully supplied by the caller: it
// adds no builder default fields. The primary and system fields every table
// carries are still created by the production path.
func (r *AppRef) NewTable(fields ...FieldSpec) *TableRef {
	r.t().Helper()
	table := &TableRef{app: r}
	table.pending = append(table.pending, fields...)
	return table
}

// TableRef is one table the builder will create. The table does not exist
// until TableID, View or Record needs it, so the schema can still grow through
// Field.
type TableRef struct {
	app *AppRef

	pending []FieldSpec
	refs    []*FieldRef
	created bool
	tableID string
	byName  map[string]data.Field
	byID    map[string]data.Field
	view    *ViewRef
}

func (r *TableRef) t() testing.TB { return r.app.t() }

// Field appends one field to the pending schema and returns its reference. It
// is only valid while the table has not been materialized; afterwards the call
// is a programming error.
func (r *TableRef) Field(spec FieldSpec) *FieldRef {
	r.t().Helper()
	if r.created {
		r.t().Fatalf("seed table already materialized: field %q must be declared before TableID, View or Record; use NewTable for a custom schema", spec.Name)
	}
	ref := &FieldRef{Name: spec.Name}
	r.pending = append(r.pending, spec)
	r.refs = append(r.refs, ref)
	return ref
}

// TableID materializes the table and returns its id. This is the deferred
// creation trigger: the table and its fields are written through the
// production CreateTable path on the first call.
func (r *TableRef) TableID() string {
	r.t().Helper()
	r.materialize()
	return r.tableID
}

// materialize creates the table once and fills the field references.
func (r *TableRef) materialize() {
	if r.created {
		return
	}
	r.created = true
	tb := r.t()
	stack := r.app.tenant.seed.stack
	inputs := make([]data.FieldInput, 0, len(r.pending))
	for _, spec := range r.pending {
		inputs = append(inputs, spec.input())
	}
	name := stack.nextName("table")
	table, err := stack.Runtime.Data.CreateTable(r.app.ctx(), r.app.AppID, data.TableInput{Name: name, Fields: inputs})
	if err != nil {
		tb.Fatalf("seed table %q: %v", name, err)
	}
	r.tableID = table.ID
	fields, err := stack.Runtime.Data.ListFields(r.app.ctx(), table.ID)
	if err != nil {
		tb.Fatalf("seed table %q: list fields: %v", name, err)
	}
	r.byName = make(map[string]data.Field, len(fields))
	r.byID = make(map[string]data.Field, len(fields))
	for _, field := range fields {
		r.byName[field.Name] = field
		r.byID[field.ID] = field
	}
	for _, ref := range r.refs {
		field, ok := r.byName[ref.Name]
		if !ok {
			tb.Fatalf("seed table %q: field %q missing after creation", name, ref.Name)
		}
		ref.FieldID = field.ID
	}
}

// FieldRef is one field of a seeded table. It is a leaf: the field id resolves
// when the table materializes, while Name is usable immediately (Record
// accepts field names).
type FieldRef struct {
	FieldID string
	Name    string
}

// RecordRef is one seeded record. It is a leaf.
type RecordRef struct {
	RecordID string
}

// ViewRef is one view of a seeded table. It is a leaf: the persisted view is
// embedded so a test can assert its name, visibility and configuration.
type ViewRef struct {
	views.View
}

// Record writes one record through records.CreateRecord, the production write
// path: type, required, unique and sequence validation run immediately, so a
// broken fixture fails the test instead of surfacing in an assertion later.
// Keys may be field names (usable before materialization) or field ids.
func (r *TableRef) Record(values map[string]any) *RecordRef {
	r.t().Helper()
	r.materialize()
	tb := r.t()
	stack := r.app.tenant.seed.stack
	dataValues := make(map[string]any, len(values))
	for key, value := range values {
		id, ok := r.fieldID(key)
		if !ok {
			tb.Fatalf("seed record: unknown field %q (neither a field name nor a field id)", key)
		}
		dataValues[id] = value
	}
	record, err := stack.Runtime.Records.CreateRecord(r.app.ctx(), r.tableID, records.RecordWrite{Data: dataValues})
	if err != nil {
		tb.Fatalf("seed record: %v", err)
	}
	return &RecordRef{RecordID: record.ID}
}

func (r *TableRef) fieldID(key string) (string, bool) {
	if field, ok := r.byName[key]; ok {
		return field.ID, true
	}
	if field, ok := r.byID[key]; ok {
		return field.ID, true
	}
	return "", false
}

// ViewOpt overrides one member of the default view. A zero member is left
// untouched, so the default configuration of the production view hook is what
// the test observes unless it asks for a change.
type ViewOpt struct {
	Name       string
	Visibility views.Visibility
	Filter     map[string]any
	Sort       []query.SortKey
	Fields     []views.FieldSetting
}

// View returns the grid view the table was created with, applying the
// overrides through the production view API. The name, filter, sort and field
// list are updated in place; a different visibility cannot be expressed by an
// update and therefore creates a view of its own.
func (r *TableRef) View(opts ...ViewOpt) *ViewRef {
	r.t().Helper()
	r.materialize()
	if r.view != nil {
		if len(opts) > 0 {
			r.t().Fatalf("seed view already materialized: pass ViewOpt to the first View call")
		}
		return r.view
	}
	tb := r.t()
	stack := r.app.tenant.seed.stack
	list, err := stack.Runtime.Views.List(r.app.ctx(), r.tableID)
	if err != nil {
		tb.Fatalf("seed view: list views: %v", err)
	}
	if len(list) == 0 {
		tb.Fatalf("seed view: table %s has no default view", r.tableID)
	}
	def := list[0]
	for _, view := range list {
		if view.Name == views.DefaultViewName {
			def = view
			break
		}
	}
	view := def
	if override, ok := mergeViewOpts(opts); ok {
		override = r.resolveViewOpt(override)
		name := override.Name
		if name == "" {
			name = def.Name
		}
		config, err := viewSections(override)
		if err != nil {
			tb.Fatalf("seed view: %v", err)
		}
		switch {
		case override.Visibility != "" && override.Visibility != def.Visibility:
			view, err = stack.Runtime.Views.Create(r.app.ctx(), r.tableID, views.Input{
				Name: name, Type: string(views.TypeGrid), Visibility: string(override.Visibility), Config: config,
			})
		case name != def.Name || len(config) > 0:
			view, err = stack.Runtime.Views.Update(r.app.ctx(), def.ID, views.Patch{Name: &name, Config: config})
		}
		if err != nil {
			tb.Fatalf("seed view: %v", err)
		}
	}
	r.view = &ViewRef{View: view}
	return r.view
}

// mergeViewOpts folds the overrides in order; a later opt wins.
func mergeViewOpts(opts []ViewOpt) (ViewOpt, bool) {
	var out ViewOpt
	for _, opt := range opts {
		if opt.Name != "" {
			out.Name = opt.Name
		}
		if opt.Visibility != "" {
			out.Visibility = opt.Visibility
		}
		if opt.Filter != nil {
			out.Filter = opt.Filter
		}
		if opt.Sort != nil {
			out.Sort = opt.Sort
		}
		if opt.Fields != nil {
			out.Fields = opt.Fields
		}
	}
	pending := out.Name != "" || out.Visibility != "" || out.Filter != nil || out.Sort != nil || out.Fields != nil
	return out, pending
}

// viewSections renders the present overrides as view configuration sections.
func viewSections(override ViewOpt) (map[string]json.RawMessage, error) {
	sections := map[string]json.RawMessage{}
	for name, value := range map[string]any{
		"filter": override.Filter,
		"sort":   override.Sort,
		"fields": override.Fields,
	} {
		if value == nil {
			continue
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("marshal view %s: %w", name, err)
		}
		sections[name] = raw
	}
	return sections, nil
}

// resolveViewOpt rewrites the builder-facing field references of an override
// into field ids. A test may name a field ("amount") instead of quoting the id
// it can only read after materialization; the id form is accepted unchanged.
func (r *TableRef) resolveViewOpt(override ViewOpt) ViewOpt {
	if override.Filter != nil {
		if resolved, ok := r.resolveFilterValue(override.Filter).(map[string]any); ok {
			override.Filter = resolved
		}
	}
	if override.Sort != nil {
		resolved := make([]query.SortKey, len(override.Sort))
		for index, key := range override.Sort {
			if field, ok := r.byName[key.Field]; ok {
				key.Field = field.ID
			}
			resolved[index] = key
		}
		override.Sort = resolved
	}
	if override.Fields != nil {
		resolved := make([]views.FieldSetting, len(override.Fields))
		for index, entry := range override.Fields {
			if field, ok := r.byName[entry.Field]; ok {
				entry.Field = field.ID
			}
			resolved[index] = entry
		}
		override.Fields = resolved
	}
	return override
}

// resolveFilterValue walks the query filter vocabulary and replaces a field
// name under a "field" key with the field id.
func (r *TableRef) resolveFilterValue(node any) any {
	switch typed := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, value := range typed {
			if key == "field" {
				if name, ok := value.(string); ok {
					if field, ok := r.byName[name]; ok {
						out[key] = field.ID
						continue
					}
				}
			}
			out[key] = r.resolveFilterValue(value)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for index, value := range typed {
			out[index] = r.resolveFilterValue(value)
		}
		return out
	default:
		return node
	}
}
