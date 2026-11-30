package query_test

import (
	"encoding/json"
	"net/http"
	"sort"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// semanticFixture is one table with every M1 value family and seven records
// that cover missing keys, empty strings, empty arrays, case variants, negative
// numbers, date boundaries and both person shapes.
type semanticFixture struct {
	fixture
	alice string
	bob   string
	// fields is keyed by field ID, byName maps the logical fixture name to it.
	fields map[string]refField
	byName map[string]string
	rows   []refRow
}

func newSemanticFixture(t *testing.T, h *harness) semanticFixture {
	t.Helper()
	f := newFixture(t, h)
	alice := f.owner
	bob := h.user(f.tenant, "bob-"+testIDs.New())
	fields := map[string]refField{}
	byName := map[string]string{}
	register := func(name string, field data.Field) {
		ref := newRefField(field)
		fields[ref.id] = ref
		byName[name] = ref.id
	}

	register("title", data.Field{ID: f.primary, Type: fieldtype.Text})
	number := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "n", Type: fieldtype.Number, Property: map[string]any{"precision": 2}})
	register("n", number)
	date := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "d", Type: fieldtype.Date})
	register("d", date)
	dateTime := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "dt", Type: fieldtype.Date, Property: map[string]any{"format": "datetime"}})
	register("dt", dateTime)
	options := []fieldtype.Option{{ID: "opt-red", Name: "Red"}, {ID: "opt-blue", Name: "Blue"}}
	single := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "s", Type: fieldtype.SingleSelect, Options: options})
	register("s", single)
	multi := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "m", Type: fieldtype.MultiSelect, Options: options})
	register("m", multi)
	checkbox := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "c", Type: fieldtype.Checkbox})
	register("c", checkbox)
	user := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "u", Type: fieldtype.User})
	register("u", user)
	users := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "us", Type: fieldtype.User, Property: map[string]any{"multiple": true}})
	register("us", users)
	phone := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "ph", Type: fieldtype.Phone})
	register("ph", phone)
	link := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "url", Type: fieldtype.URL})
	register("url", link)
	auto := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "no", Type: fieldtype.AutoNumber})
	register("no", auto)

	id := func(name string) string { return byName[name] }
	seed := []map[string]any{
		{
			id("title"): "Alpha", id("n"): "1.10", id("d"): "2025-01-01", id("dt"): "2025-01-01T00:00:00Z",
			id("s"): "opt-red", id("m"): []string{"opt-red"}, id("c"): true,
			id("u"): alice, id("us"): []string{alice},
			id("ph"): "+8613800000001", id("url"): "https://example.test/a",
		},
		{
			id("title"): "beta", id("n"): "2", id("d"): "2025-06-15", id("dt"): "2025-06-15T12:30:00Z",
			id("s"): "opt-blue", id("m"): []string{"opt-red", "opt-blue"}, id("c"): false,
			id("u"): bob, id("us"): []string{bob},
			id("ph"): "+8613800000002", id("url"): "https://example.test/b",
		},
		{
			id("title"): "ALPHA_100%", id("n"): "-3.5", id("d"): "2025-12-31", id("dt"): "2025-12-31T23:59:59Z",
			id("s"): "opt-red", id("m"): []string{"opt-blue"}, id("c"): true,
			id("u"):  alice,
			id("ph"): "+8613800000003", id("url"): "https://example.test/c",
		},
		{id("title"): ""},
		{},
		{
			id("title"): "gamma", id("n"): "10", id("d"): "2025-05-01", id("dt"): "2025-05-01T09:00:00Z",
			id("s"): "opt-blue", id("m"): []string{}, id("c"): false,
			id("u"): bob, id("us"): []string{alice, bob},
		},
		{
			id("title"): "  spaced  ", id("n"): "0", id("d"): "2025-05-02", id("dt"): "2025-05-02T00:00:00Z",
			id("s"): "opt-red", id("m"): []string{"opt-red"}, id("c"): false,
			id("u"): alice, id("us"): []string{alice, bob},
		},
	}
	rows := make([]refRow, 0, len(seed))
	for _, cellData := range seed {
		record := h.mustCreate(f.table, f.tenant, f.owner, cellData)
		stored, _ := record["data"].(map[string]any)
		rows = append(rows, refRow{id: record["id"].(string), data: stored})
	}
	return semanticFixture{fixture: f, alice: alice, bob: bob, fields: fields, byName: byName, rows: rows}
}

// queryIDs runs one filter through the endpoint and returns the record IDs in
// page order.
func queryIDs(t *testing.T, h *harness, sf semanticFixture, filter map[string]any) []string {
	t.Helper()
	res := h.queryRecords(sf.table, sf.tenant, sf.owner, map[string]any{"filter": filter, "limit": 100})
	if res.status != http.StatusOK {
		t.Fatalf("query %v = %d %s", filter, res.status, res.raw)
	}
	return recordIDs(res)
}

func refIDs(sf semanticFixture, filter map[string]any) []string {
	out := make([]string, 0, len(sf.rows))
	for _, row := range sf.rows {
		if refMatches(sf.fields, row, filter) {
			out = append(out, row.id)
		}
	}
	return out
}

func leaf(fieldID, op string, value any) map[string]any {
	node := map[string]any{"field": fieldID, "op": op}
	if value != nil {
		node["value"] = value
	}
	return node
}

// TestFilterSemanticsMatchTheReference compares the compiled query against the
// in-process reference implementation for every value family.
func TestFilterSemanticsMatchTheReference(t *testing.T) {
	h := newHarness(t)
	sf := newSemanticFixture(t, h)
	id := func(name string) string { return sf.byName[name] }

	cases := map[string]map[string]any{
		"text eq is case sensitive":        leaf(id("title"), "eq", "Alpha"),
		"text eq lower case":               leaf(id("title"), "eq", "alpha"),
		"text contains ignores case":       leaf(id("title"), "contains", "Alpha"),
		"text contains literal percent":    leaf(id("title"), "contains", "%"),
		"text contains literal underscore": leaf(id("title"), "contains", "_"),
		"text starts with ignores case":    leaf(id("title"), "starts_with", "al"),
		"text ends with ignores case":      leaf(id("title"), "ends_with", "TA"),
		"text neq":                         leaf(id("title"), "neq", "Alpha"),
		"text is empty":                    leaf(id("title"), "is_empty", nil),
		"text is not empty":                leaf(id("title"), "is_not_empty", nil),
		"number eq canonical decimal":      leaf(id("n"), "eq", 1.1),
		"number eq numeric string":         leaf(id("n"), "eq", "1.10"),
		"number gt":                        leaf(id("n"), "gt", 1),
		"number gte zero":                  leaf(id("n"), "gte", 0),
		"number lt zero":                   leaf(id("n"), "lt", 0),
		"number between":                   leaf(id("n"), "between", []any{1, 10}),
		"number is empty":                  leaf(id("n"), "is_empty", nil),
		"date eq":                          leaf(id("d"), "eq", "2025-05-01"),
		"date gte boundary":                leaf(id("d"), "gte", "2025-12-31"),
		"date between inclusive":           leaf(id("d"), "between", []any{"2025-05-01", "2025-06-15"}),
		"date between reversed is empty":   leaf(id("d"), "between", []any{"2025-06-15", "2025-05-01"}),
		"datetime eq":                      leaf(id("dt"), "eq", "2025-06-15T12:30:00Z"),
		"datetime between day bounds":      leaf(id("dt"), "between", []any{"2025-01-01", "2025-01-01"}),
		"datetime gte":                     leaf(id("dt"), "gte", "2025-05-02T00:00:00Z"),
		"single select by name":            leaf(id("s"), "eq", "Red"),
		"single select by id":              leaf(id("s"), "eq", "opt-blue"),
		"single select neq":                leaf(id("s"), "neq", "opt-red"),
		"multi select has any":             leaf(id("m"), "has_any", []any{"opt-red"}),
		"multi select has all":             leaf(id("m"), "has_all", []any{"opt-red", "opt-blue"}),
		"multi select empty":               leaf(id("m"), "is_empty", nil),
		"checkbox true":                    leaf(id("c"), "eq", true),
		"checkbox false":                   leaf(id("c"), "eq", false),
		"checkbox not empty":               leaf(id("c"), "is_not_empty", nil),
		"person has member":                leaf(id("u"), "has_member", sf.bob),
		"multi person has member":          leaf(id("us"), "has_member", sf.bob),
		"phone contains":                   leaf(id("ph"), "contains", "0003"),
		"url starts with":                  leaf(id("url"), "starts_with", "https://example.test"),
		"auto number gt":                   leaf(id("no"), "gt", 3),
		"auto number between":              leaf(id("no"), "between", []any{2, 5}),
		"not":                              map[string]any{"not": leaf(id("title"), "eq", "Alpha")},
		"or":                               map[string]any{"or": []any{leaf(id("title"), "eq", "Alpha"), leaf(id("title"), "eq", "beta")}},
		"and":                              map[string]any{"and": []any{leaf(id("n"), "gt", 0), leaf(id("title"), "is_not_empty", nil)}},
		"three level nesting": map[string]any{"and": []any{
			leaf(id("title"), "is_not_empty", nil),
			map[string]any{"or": []any{
				leaf(id("n"), "lt", 0),
				map[string]any{"not": leaf(id("c"), "eq", true)},
			}},
		}},
	}
	names := make([]string, 0, len(cases))
	for name := range cases {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		filter := cases[name]
		want := refIDs(sf, filter)
		got := queryIDs(t, h, sf, filter)
		if !sameIDs(got, want) {
			t.Fatalf("%s: query returned %v, reference %v (filter %v)", name, got, want, filter)
		}
	}
}

// TestFilterSemanticsSpotChecks states a few expectations literally, so the
// parity test above cannot pass by both implementations sharing a mistake.
func TestFilterSemanticsSpotChecks(t *testing.T) {
	h := newHarness(t)
	sf := newSemanticFixture(t, h)
	id := func(name string) string { return sf.byName[name] }
	r := func(index int) string { return sf.rows[index].id }

	cases := []struct {
		name   string
		filter map[string]any
		want   []string
	}{
		{"case sensitive eq", leaf(id("title"), "eq", "Alpha"), []string{r(0)}},
		{"case insensitive contains", leaf(id("title"), "contains", "Alpha"), []string{r(0), r(2)}},
		{"literal percent", leaf(id("title"), "contains", "%"), []string{r(2)}},
		{"decimal string equality", leaf(id("n"), "eq", "1.1"), []string{r(0)}},
		{"date between is inclusive", leaf(id("d"), "between", []any{"2025-05-01", "2025-06-15"}), []string{r(1), r(5), r(6)}},
		{"multi select has all", leaf(id("m"), "has_all", []any{"opt-red", "opt-blue"}), []string{r(1)}},
		{"empty covers empty string and missing", leaf(id("title"), "is_empty", nil), []string{r(3), r(4)}},
		{"is not empty is the complement", leaf(id("title"), "is_not_empty", nil), []string{r(0), r(1), r(2), r(5), r(6)}},
	}
	for _, test := range cases {
		got := queryIDs(t, h, sf, test.filter)
		if !sameIDs(got, test.want) {
			t.Fatalf("%s: got %v, want %v", test.name, got, test.want)
		}
	}
}

func sameIDs(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

var _ = json.Marshal
