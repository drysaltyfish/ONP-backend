package testutil

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/identity"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/bitnp/onp-backend/internal/views"
)

func TestMain(m *testing.M) { Main(m) }

// TestStackAuthentication pins the default credential of a stack: a request
// with no session is rejected by the production authentication middleware,
// while the X-Test-Tenant headers authenticate an arbitrary principal so the
// request reaches the router.
func TestStackAuthentication(t *testing.T) {
	s := NewStack(t)

	res := do(t, s.Client(), http.MethodGet, s.Server.URL+"/v1/no-such-route", nil)
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated request = %d, want 401 (%s)", res.StatusCode, res.body)
	}
	if !strings.Contains(res.body, "auth.token_missing") {
		t.Fatalf("unauthenticated error = %s, want auth.token_missing", res.body)
	}

	res = do(t, s.Client(), http.MethodGet, s.Server.URL+"/v1/no-such-route", map[string]string{
		HeaderTenant: "tenant-1",
		HeaderUser:   "user-1",
	})
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("authenticated request = %d, want 404 after authentication (%s)", res.StatusCode, res.body)
	}

	// A real bearer token is not the testing credential; it goes to the
	// identity authenticator, which rejects an unknown token.
	res = do(t, s.Client(), http.MethodGet, s.Server.URL+"/v1/no-such-route", map[string]string{
		"Authorization": "Bearer not-a-session-token",
	})
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("invalid bearer token = %d, want 401 (%s)", res.StatusCode, res.body)
	}

	// The tenant:user form of X-Test-Tenant is accepted as well.
	res = do(t, s.Client(), http.MethodGet, s.Server.URL+"/v1/no-such-route", map[string]string{
		HeaderTenant: "tenant-2:user-2",
	})
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("tenant:user header = %d, want 404 after authentication (%s)", res.StatusCode, res.body)
	}
}

type apiResult struct {
	StatusCode int
	body       string
}

func do(t *testing.T, client *http.Client, method, url string, headers map[string]string) apiResult {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, url, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return apiResult{StatusCode: res.StatusCode, body: string(body)}
}

// TestSeedScopeIsOneSession pins the isolation contract: the lazy default
// tenant lives for one seed session only, while NewTenant/NewApp always
// create new rows. The cached refs are the same pointer within a session.
func TestSeedScopeIsOneSession(t *testing.T) {
	s := NewStack(t)
	first := s.Seed()
	second := s.Seed()
	if first == second {
		t.Fatal("Seed() must return a new session each call")
	}

	tenant := first.Tenant()
	if first.Tenant() != tenant {
		t.Fatal("the default tenant must be cached for the seed session")
	}
	if tenant.TenantID == "" || tenant.UserID == "" {
		t.Fatalf("seeded tenant ref is incomplete: %+v", tenant)
	}
	other := second.Tenant()
	if other.TenantID == tenant.TenantID {
		t.Fatal("two seed sessions must not share the default tenant")
	}
	if third := first.NewTenant(); third.TenantID == tenant.TenantID || third.TenantID == other.TenantID {
		t.Fatal("NewTenant must always create a new tenant")
	}

	app := tenant.App()
	if tenant.App() != app {
		t.Fatal("the default app must be cached on the tenant ref")
	}
	if app.AppID == "" {
		t.Fatal("seeded app ref is incomplete")
	}
	if other.App().AppID == app.AppID {
		t.Fatal("two tenants must not share an app")
	}
	if tenant.NewApp().AppID == app.AppID {
		t.Fatal("NewApp must always create a new app")
	}

	// The seeded tenant, user and app exist in the database: an
	// authenticated read of the current identity succeeds.
	res := do(t, s.Client(), http.MethodGet, s.Server.URL+"/v1/auth/me", map[string]string{
		HeaderTenant: tenant.TenantID,
		HeaderUser:   tenant.UserID,
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/auth/me = %d, want 200 (%s)", res.StatusCode, res.body)
	}
	if !strings.Contains(res.body, tenant.TenantID) || !strings.Contains(res.body, tenant.UserID) {
		t.Fatalf("GET /v1/auth/me = %s, want the seeded tenant and user", res.body)
	}
}

// TestLoginAsUsesARealSession covers the opt-in real-session path: LoginAs
// logs in over POST /v1/auth/login and the returned client carries the access
// token, so protected endpoints work without the X-Test-* headers. A user
// whose password is unknown is reset to DefaultPassword on the way.
func TestLoginAsUsesARealSession(t *testing.T) {
	s := NewStack(t)
	tenant := s.Seed().Tenant()

	client := s.LoginAs(tenant.UserID)
	res := do(t, client, http.MethodGet, s.Server.URL+"/v1/auth/me", nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/auth/me with a session = %d, want 200 (%s)", res.StatusCode, res.body)
	}
	if !strings.Contains(res.body, tenant.TenantID) {
		t.Fatalf("GET /v1/auth/me = %s, want tenant %s", res.body, tenant.TenantID)
	}

	// A member whose password the test did not choose is reset before login.
	member, err := s.Runtime.Identity.CreateUser(context.Background(), tenantAdminActor(tenant.TenantID), identity.CreateUserRequest{
		Username: "member-1", Email: "member-1@example.test", Password: "another-password-99",
	})
	if err != nil {
		t.Fatalf("create member: %v", err)
	}
	memberClient := s.LoginAs(member.ID)
	res = do(t, memberClient, http.MethodGet, s.Server.URL+"/v1/auth/me", nil)
	if res.StatusCode != http.StatusOK || !strings.Contains(res.body, member.ID) {
		t.Fatalf("member session = %d %s, want 200 with %s", res.StatusCode, res.body, member.ID)
	}
}

// TestTableMaterializesOnFirstUse pins the deferred materialization: Table and
// Field only record the schema, the table row appears when TableID is first
// read, and Field after that is a programming error reported through Fatalf.
func TestTableMaterializesOnFirstUse(t *testing.T) {
	s := NewStack(t)
	app := s.Seed().Tenant().App()
	if got := len(listTables(t, s, app)); got != 1 {
		t.Fatalf("tables after app creation = %d, want the default table only", got)
	}

	table := app.Table()
	amount := table.Field(FieldSpec{Name: "amount", Type: fieldtype.Number})
	if amount.Name != "amount" {
		t.Fatalf("field name = %q, want amount", amount.Name)
	}
	if amount.FieldID != "" {
		t.Fatal("FieldID must stay unresolved until the table materializes")
	}
	if got := len(listTables(t, s, app)); got != 1 {
		t.Fatalf("tables before the first consumption = %d, want no hidden table", got)
	}

	if table.TableID() == "" {
		t.Fatal("TableID must materialize the table")
	}
	if amount.FieldID == "" {
		t.Fatal("FieldID must be resolved once the table materialized")
	}
	if got := len(listTables(t, s, app)); got != 2 {
		t.Fatalf("tables after materialization = %d, want the default table plus the seeded one", got)
	}
	// The field really exists on the created table.
	fields, err := s.Runtime.Data.ListFields(app.ctx(), table.TableID())
	if err != nil {
		t.Fatalf("list fields: %v", err)
	}
	if !containsField(fields, "amount") || amount.FieldID != fieldID(fields, "amount") {
		t.Fatalf("seeded field not created as expected: %+v", fields)
	}

	// Field() after materialization is a programming error, reported with
	// Fatalf instead of a broken table.
	fake := &fakeTB{T: t}
	late := &Seed{stack: s, t: fake}
	lateTable := late.Tenant().App().Table()
	lateTable.TableID()
	callFatal(fake, func() { lateTable.Field(FieldSpec{Name: "late"}) })
	if !fake.fatal {
		t.Fatal("Field after materialization must fail the test")
	}
	if !strings.Contains(fake.message, "materialize") {
		t.Fatalf("Field error = %q, want a materialization explanation", fake.message)
	}
}

// fakeTB captures the builder's Fatalf instead of failing the running test.
// Embedding *testing.T satisfies testing.TB; Helper is a no-op so the builder
// can run on its own goroutine and stop it with runtime.Goexit.
type fakeTB struct {
	*testing.T
	fatal   bool
	message string
}

func (f *fakeTB) Helper() {}

func (f *fakeTB) Fatalf(format string, args ...any) {
	f.fatal = true
	f.message = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// callFatal runs fn on its own goroutine so its Fatalf cannot end the test.
func callFatal(fake *fakeTB, fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	<-done
}

func listTables(t *testing.T, s *Stack, app *AppRef) []data.Table {
	t.Helper()
	tables, err := s.Runtime.Data.ListTables(app.ctx(), app.AppID)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	return tables
}

func containsField(fields []data.Field, name string) bool {
	for _, field := range fields {
		if field.Name == name {
			return true
		}
	}
	return false
}

func fieldID(fields []data.Field, name string) string {
	for _, field := range fields {
		if field.Name == name {
			return field.ID
		}
	}
	return ""
}

// TestViewDefaultsComeFromTheProductionHook pins the default grid view item by
// item: the name, the type, the visibility, the field list in table order with
// no hidden column and no width, the row height and the absent filter and
// sort.
func TestViewDefaultsComeFromTheProductionHook(t *testing.T) {
	s := NewStack(t)
	app := s.Seed().Tenant().App()
	table := app.Table()
	amount := table.Field(FieldSpec{Name: "amount", Type: fieldtype.Number})
	view := table.View()

	if view.Name != "表格" {
		t.Fatalf("default view name = %q, want the production default %q", view.Name, views.DefaultViewName)
	}
	if view.Type != views.TypeGrid {
		t.Fatalf("default view type = %q, want grid", view.Type)
	}
	if view.Visibility != views.VisibilityPublic {
		t.Fatalf("default view visibility = %q, want public", view.Visibility)
	}
	if view.Config.RowHeight != views.RowHeightShort {
		t.Fatalf("default row height = %q, want short", view.Config.RowHeight)
	}
	if view.Config.Filter != nil {
		t.Fatalf("default view filter = %v, want none", view.Config.Filter)
	}
	if len(view.Config.Sort) != 0 {
		t.Fatalf("default view sort = %v, want none", view.Config.Sort)
	}
	fields := listFields(t, s, app, table)
	if len(view.Config.Fields) != len(fields) {
		t.Fatalf("default view fields = %d, want every table field (%d)", len(view.Config.Fields), len(fields))
	}
	for index, entry := range view.Config.Fields {
		if entry.Field != fields[index].ID {
			t.Fatalf("default view field %d = %q, want %q (table order)", index, entry.Field, fields[index].ID)
		}
		if entry.Hidden {
			t.Fatalf("default view hides field %q", entry.Field)
		}
		if entry.Width != nil {
			t.Fatalf("default view sets width on %q", entry.Field)
		}
	}
	if amount.FieldID == "" {
		t.Fatal("the table must materialize before the view is read")
	}

	stored, err := s.Runtime.Views.Get(app.ctx(), view.ID)
	if err != nil {
		t.Fatalf("load the view: %v", err)
	}
	if stored.ID != view.ID || stored.TableID != table.TableID() || stored.Version != view.Version {
		t.Fatalf("View() returned a view that is not the stored default: %+v", stored)
	}
}

// TestViewOptOverridesTheView covers the name/filter/sort/fields overrides of
// the stored default view and the visibility override, which the update API
// cannot express and therefore creates a view of its own.
func TestViewOptOverridesTheView(t *testing.T) {
	s := NewStack(t)
	app := s.Seed().Tenant().App()

	table := app.Table()
	status := table.Field(FieldSpec{Name: "status", Type: fieldtype.Text})
	view := table.View(ViewOpt{
		Name:   "待办",
		Filter: map[string]any{"field": status.Name, "op": "is_not_empty"},
		Sort:   []query.SortKey{{Field: status.Name, Direction: "desc"}},
	})
	if view.Name != "待办" {
		t.Fatalf("overridden name = %q, want 待办", view.Name)
	}
	if view.Config.Filter == nil || view.Config.Filter["op"] != "is_not_empty" {
		t.Fatalf("overridden filter = %v", view.Config.Filter)
	}
	if len(view.Config.Sort) != 1 || view.Config.Sort[0].Field != status.FieldID || view.Config.Sort[0].Direction != "desc" {
		t.Fatalf("overridden sort = %v, want the resolved field id %q", view.Config.Sort, status.FieldID)
	}
	stored, err := s.Runtime.Views.Get(app.ctx(), view.ID)
	if err != nil {
		t.Fatalf("load the overridden view: %v", err)
	}
	if stored.Name != "待办" || stored.Config.Filter == nil || len(stored.Config.Sort) != 1 {
		t.Fatalf("the override was not persisted: %+v", stored)
	}

	hiddenTable := app.Table()
	hidden := hiddenTable.Field(FieldSpec{Name: "note", Type: fieldtype.Text})
	masked := hiddenTable.View(ViewOpt{Fields: []views.FieldSetting{
		{Field: hidden.Name, Hidden: true, Width: width(180)},
	}})
	if len(masked.Config.Fields) != 1 || !masked.Config.Fields[0].Hidden || masked.Config.Fields[0].Width == nil || *masked.Config.Fields[0].Width != 180 {
		t.Fatalf("overridden field settings = %+v", masked.Config.Fields)
	}

	personalTable := app.Table()
	personal := personalTable.View(ViewOpt{Name: "我的视图", Visibility: views.VisibilityPersonal})
	if personal.Visibility != views.VisibilityPersonal || personal.Name != "我的视图" {
		t.Fatalf("overridden visibility = %+v", personal.View)
	}
	list, err := s.Runtime.Views.List(app.ctx(), personalTable.TableID())
	if err != nil {
		t.Fatalf("list views: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("views after the visibility override = %d, want the default view plus the personal one", len(list))
	}
}

// TestNewTableAddsNoBuilderDefaultFields checks that NewTable creates exactly
// the production schema (primary plus system fields) with the caller's fields
// appended, without injecting builder defaults.
func TestNewTableAddsNoBuilderDefaultFields(t *testing.T) {
	s := NewStack(t)
	app := s.Seed().Tenant().App()

	bare := app.NewTable()
	fields := listFields(t, s, app, bare)
	want := []string{"标题", "创建时间", "创建人", "更新时间", "更新人"}
	if got := fieldNames(fields); !equalStrings(got, want) {
		t.Fatalf("NewTable() fields = %v, want the production defaults %v", got, want)
	}

	custom := app.NewTable(FieldSpec{Name: "amount", Type: fieldtype.Number})
	fields = listFields(t, s, app, custom)
	if got := fieldNames(fields); !equalStrings(got, append(want, "amount")) {
		t.Fatalf("NewTable(fields...) fields = %v, want %v", got, append(want, "amount"))
	}
}

// TestRecordUsesTheProductionWritePath creates a record through
// records.CreateRecord: the field name key is translated to the field id, the
// record is readable back with version 1, and a validation failure fails the
// test immediately instead of surfacing later.
func TestRecordUsesTheProductionWritePath(t *testing.T) {
	s := NewStack(t)
	tenant := s.Seed().Tenant()
	app := tenant.App()
	table := app.Table()
	amount := table.Field(FieldSpec{Name: "amount", Type: fieldtype.Number})
	view := table.View()
	record := table.Record(map[string]any{amount.Name: 42})
	if record.RecordID == "" {
		t.Fatal("Record must return the created record id")
	}

	res := do(t, s.Client(), http.MethodGet, s.Server.URL+"/v1/views/"+view.ID+"/records", map[string]string{
		HeaderTenant: tenant.TenantID,
		HeaderUser:   tenant.UserID,
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET view records = %d, want 200 (%s)", res.StatusCode, res.body)
	}
	if !strings.Contains(res.body, record.RecordID) || !strings.Contains(res.body, "\"version\":1") {
		t.Fatalf("view records = %s, want the seeded record with version 1", res.body)
	}

	// A record the production validation refuses fails the test right away.
	fake := &fakeTB{T: t}
	late := &Seed{stack: s, t: fake}
	lateTable := late.Tenant().App().Table()
	lateAmount := lateTable.Field(FieldSpec{Name: "amount", Type: fieldtype.Number})
	callFatal(fake, func() { lateTable.Record(map[string]any{lateAmount.Name: "not a number"}) })
	if !fake.fatal {
		t.Fatal("a record the production validation refuses must fail the test")
	}
}

func width(value int) *int { return &value }
func listFields(t *testing.T, s *Stack, app *AppRef, table *TableRef) []data.Field {
	t.Helper()
	fields, err := s.Runtime.Data.ListFields(app.ctx(), table.TableID())
	if err != nil {
		t.Fatalf("list fields: %v", err)
	}
	return fields
}

func fieldNames(fields []data.Field) []string {
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		out = append(out, field.Name)
	}
	return out
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}
