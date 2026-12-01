package data

import (
	"context"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ddlQuerier records the DDL the index lifecycle issues without touching a
// database: the lifecycle is the seam under test, PostgreSQL is not.
type ddlQuerier struct{ statements []string }

func (q *ddlQuerier) Exec(_ context.Context, statement string, _ ...any) (pgconn.CommandTag, error) {
	q.statements = append(q.statements, statement)
	var tag pgconn.CommandTag
	return tag, nil
}

func (q *ddlQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, nil }
func (q *ddlQuerier) QueryRow(context.Context, string, ...any) pgx.Row        { return nil }

var _ db.Querier = (*ddlQuerier)(nil)

// created returns the CREATE INDEX statements in issue order.
func (q *ddlQuerier) created() []string {
	var out []string
	for _, statement := range q.statements {
		if strings.HasPrefix(statement, "CREATE INDEX") {
			out = append(out, statement)
		}
	}
	return out
}

// textRegistration declares the text type with the given index strategy. It
// is deliberately a whole standalone declaration: the test builds its own
// registry, so nothing here may fall back to a process-wide one.
func textRegistration(spec fieldtype.IndexSpec) fieldtype.Registration {
	return fieldtype.Registration{
		Type:  fieldtype.Text,
		Label: "文本",
		Kind:  fieldtype.KindText,
		Index: spec,
		NormalizeProperty: func(map[string]any) (map[string]any, error) {
			return map[string]any{}, nil
		},
		NormalizeValue: func(any, fieldtype.ValueContext) (any, error) { return nil, nil },
	}
}

// TestFieldIndexComesFromTheServiceRegistry is the red case of the P1 finding
// "注入的 fieldtype.Registry 在 data 内部被 fieldtype.Default() 绕过": the
// service validates a definition against the registry it was built with and
// must also build its indexes from that same registry. A text type declared
// with the numeric strategy is the cheapest proof — the process-wide registry
// says IndexNone for text, so today no index is created at all.
func TestFieldIndexComesFromTheServiceRegistry(t *testing.T) {
	registry, err := fieldtype.New(textRegistration(fieldtype.IndexSpec{Kind: fieldtype.IndexBTreeNumber}))
	if err != nil {
		t.Fatalf("build registry: %v", err)
	}
	service := &Service{registry: registry}
	q := &ddlQuerier{}
	field := Field{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", TableID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", Type: fieldtype.Text}
	if err := service.ensureFieldIndex(context.Background(), q, field); err != nil {
		t.Fatalf("ensure index: %v", err)
	}
	created := q.created()
	if len(created) != 1 {
		t.Fatalf("created %d indexes, want 1: %v", len(created), created)
	}
	if !strings.Contains(created[0], "::numeric") {
		t.Fatalf("index DDL = %q, want the numeric strategy of the injected registry", created[0])
	}
}

// TestFieldIndexFollowsTheDeclarationOfANewType is the red case of "索引策略
// 来自 Registration": a type the data layer has never seen gets its index
// from its own declaration, so adding a field type does not require a second
// switch in data/index.go.
func TestFieldIndexFollowsTheDeclarationOfANewType(t *testing.T) {
	custom := fieldtype.Registration{
		Type:  fieldtype.Type("custom_score"),
		Label: "评分",
		Kind:  fieldtype.KindText,
		Index: fieldtype.IndexSpec{Kind: fieldtype.IndexGIN, Grouped: true},
		NormalizeProperty: func(map[string]any) (map[string]any, error) {
			return map[string]any{}, nil
		},
		NormalizeValue: func(any, fieldtype.ValueContext) (any, error) { return nil, nil },
	}
	registry, err := fieldtype.New(custom)
	if err != nil {
		t.Fatalf("build registry: %v", err)
	}
	service := &Service{registry: registry}
	q := &ddlQuerier{}
	field := Field{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", TableID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", Type: fieldtype.Type("custom_score")}
	if err := service.ensureFieldIndex(context.Background(), q, field); err != nil {
		t.Fatalf("ensure index: %v", err)
	}
	created := q.created()
	if len(created) != 2 {
		t.Fatalf("created %d indexes, want the value and the group index: %v", len(created), created)
	}
	if !strings.Contains(created[0], "IF NOT EXISTS") || !strings.Contains(created[0], "data->") {
		t.Fatalf("group index DDL = %q", created[0])
	}
	if !strings.Contains(created[1], "USING gin") {
		t.Fatalf("value index DDL = %q", created[1])
	}
}

// TestFieldIndexIsAbsentWhenTheDeclarationIs proves the other direction: a
// type declared without a strategy gets no index, whichever registry the
// data layer would otherwise have borrowed.
func TestFieldIndexIsAbsentWhenTheDeclarationIs(t *testing.T) {
	registry, err := fieldtype.New(textRegistration(fieldtype.IndexSpec{}))
	if err != nil {
		t.Fatalf("build registry: %v", err)
	}
	service := &Service{registry: registry}
	q := &ddlQuerier{}
	field := Field{ID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", TableID: "01ARZ3NDEKTSV4RRFFQ69G5FAW", Type: fieldtype.Text}
	if err := service.ensureFieldIndex(context.Background(), q, field); err != nil {
		t.Fatalf("ensure index: %v", err)
	}
	if created := q.created(); len(created) != 0 {
		t.Fatalf("a type without a strategy must get no index: %v", created)
	}
}
