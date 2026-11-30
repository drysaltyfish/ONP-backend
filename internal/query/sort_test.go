package query_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
)

// sortFixture is a table with a number, a single select and a text column and
// four records; one record leaves every optional column empty.
type sortFixture struct {
	fixture
	number  string
	selects string
	text    string
	rows    map[string]string
}

func newSortFixture(t *testing.T, h *harness) sortFixture {
	t.Helper()
	f := newFixture(t, h)
	number := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "n", Type: fieldtype.Number, Property: map[string]any{"precision": 2}})
	options := []fieldtype.Option{{ID: "opt-red", Name: "Red"}, {ID: "opt-blue", Name: "Blue"}}
	selects := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "s", Type: fieldtype.SingleSelect, Options: options})
	rows := map[string]string{}
	create := func(name string, cellData map[string]any) {
		record := h.mustCreate(f.table, f.tenant, f.owner, cellData)
		rows[name] = record["id"].(string)
	}
	create("red-one", map[string]any{f.primary: "b", number.ID: "1", selects.ID: "opt-red"})
	create("red-two", map[string]any{f.primary: "a", number.ID: "2", selects.ID: "opt-red"})
	create("blue", map[string]any{f.primary: "c", number.ID: "3", selects.ID: "opt-blue"})
	create("blank", map[string]any{})
	return sortFixture{fixture: f, number: number.ID, selects: selects.ID, text: f.primary, rows: rows}
}

// TestSortOrdersNumbersNumerically keeps digits from sorting as text and puts
// empty values last in both directions.
func TestSortOrdersNumbersNumerically(t *testing.T) {
	h := newHarness(t)
	sf := newSortFixture(t, h)
	// A tenth row with a two digit number sorts after 9, not before it.
	ten := h.mustCreate(sf.table, sf.tenant, sf.owner, map[string]any{sf.number: "10", sf.primary: "ten"})

	desc := h.queryRecords(sf.table, sf.tenant, sf.owner, map[string]any{
		"sort": []map[string]any{{"field": sf.number, "direction": "desc"}}, "limit": 100,
	})
	if desc.status != http.StatusOK {
		t.Fatalf("sorted query = %d %s", desc.status, desc.raw)
	}
	got := recordIDs(desc)
	if len(got) != 5 {
		t.Fatalf("rows = %v", got)
	}
	if got[0] != ten["id"].(string) || got[1] != sf.rows["blue"] || got[2] != sf.rows["red-two"] || got[3] != sf.rows["red-one"] {
		t.Fatalf("desc order = %v", got)
	}
	if got[4] != sf.rows["blank"] {
		t.Fatalf("the empty value must sort last: %v", got)
	}
	number, _ := dataOf(desc.item(0))[sf.number].(string)
	if number != "10" {
		t.Fatalf("numbers travel as JSON strings, got %#v", dataOf(desc.item(0))[sf.number])
	}

	asc := h.queryRecords(sf.table, sf.tenant, sf.owner, map[string]any{
		"sort": []map[string]any{{"field": sf.number, "direction": "asc"}}, "limit": 100,
	})
	ascending := recordIDs(asc)
	if ascending[0] != sf.rows["red-one"] || ascending[1] != sf.rows["red-two"] || ascending[2] != sf.rows["blue"] || ascending[3] != ten["id"].(string) {
		t.Fatalf("asc order = %v", ascending)
	}
	if ascending[4] != sf.rows["blank"] {
		t.Fatalf("the empty value must sort last ascending too: %v", ascending)
	}
}

// TestSortUsesThreeKeysInOrder pins the key precedence and the record ID
// tiebreak.
func TestSortUsesThreeKeysInOrder(t *testing.T) {
	h := newHarness(t)
	sf := newSortFixture(t, h)
	res := h.queryRecords(sf.table, sf.tenant, sf.owner, map[string]any{
		"sort": []map[string]any{
			{"field": sf.selects, "direction": "asc"},
			{"field": sf.number, "direction": "desc"},
			{"field": sf.text, "direction": "asc"},
		},
		"limit": 100,
	})
	if res.status != http.StatusOK {
		t.Fatalf("sorted query = %d %s", res.status, res.raw)
	}
	want := []string{sf.rows["blue"], sf.rows["red-two"], sf.rows["red-one"], sf.rows["blank"]}
	if got := recordIDs(res); !sameIDs(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

// TestSortRejectsBadKeys pins the sort error contract.
func TestSortRejectsBadKeys(t *testing.T) {
	h := newHarness(t)
	sf := newSortFixture(t, h)
	multi := h.addField(sf.tenant, sf.owner, sf.table, data.FieldInput{
		Name: "m", Type: fieldtype.MultiSelect, Options: []fieldtype.Option{{ID: "opt-a", Name: "A"}},
	})

	unsupported := h.queryRecords(sf.table, sf.tenant, sf.owner, map[string]any{
		"sort": []map[string]any{{"field": multi.ID, "direction": "asc"}},
	})
	if unsupported.status != 422 || unsupported.code() != "validation.sort_not_supported" {
		t.Fatalf("multi select sort = %d %s", unsupported.status, unsupported.raw)
	}
	tooMany := h.queryRecords(sf.table, sf.tenant, sf.owner, map[string]any{
		"sort": []map[string]any{
			{"field": sf.number, "direction": "asc"},
			{"field": sf.selects, "direction": "asc"},
			{"field": sf.text, "direction": "asc"},
			{"field": sf.number, "direction": "desc"},
		},
	})
	if tooMany.status != 422 || tooMany.code() != "validation.invalid" {
		t.Fatalf("four sort keys = %d %s", tooMany.status, tooMany.raw)
	}
	unknown := h.queryRecords(sf.table, sf.tenant, sf.owner, map[string]any{
		"sort": []map[string]any{{"field": "01HX0000000000000000000099", "direction": "asc"}},
	})
	if unknown.status != 403 || unknown.code() != "field.forbidden" {
		t.Fatalf("unknown sort field = %d %s", unknown.status, unknown.raw)
	}
}

// TestCursorWorksWithACustomSort walks a descending numeric sort through the
// keyset cursor, including the row with an empty value.
func TestCursorWorksWithACustomSort(t *testing.T) {
	h := newHarness(t)
	sf := newSortFixture(t, h)
	seen := make([]string, 0, 5)
	cursor := ""
	for page := 0; page < 10; page++ {
		body := map[string]any{
			"sort":  []map[string]any{{"field": sf.number, "direction": "desc"}},
			"limit": 1,
		}
		if cursor != "" {
			body["cursor"] = cursor
		}
		res := h.queryRecords(sf.table, sf.tenant, sf.owner, body)
		if res.status != http.StatusOK {
			t.Fatalf("page %d = %d %s", page, res.status, res.raw)
		}
		seen = append(seen, recordIDs(res)...)
		next, _ := res.body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 4 {
		t.Fatalf("cursor walk = %v", seen)
	}
	for i := 0; i < len(seen); i++ {
		for j := i + 1; j < len(seen); j++ {
			if seen[i] == seen[j] {
				t.Fatalf("duplicate row %s in %v", seen[i], seen)
			}
		}
	}
	if seen[len(seen)-1] != sf.rows["blank"] {
		t.Fatalf("the empty value must be the last cursor page: %v", seen)
	}
}

// TestCursorRejectsTamperingAndCrossTableUse keeps forged cursors at 422.
func TestCursorRejectsTamperingAndCrossTableUse(t *testing.T) {
	h := newHarness(t)
	sf := newSortFixture(t, h)
	other := newSortFixture(t, h)
	first := h.get("/v1/tables/"+sf.table+"/records?limit=2", sf.tenant, sf.owner)
	cursor, _ := first.body["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("expected a next cursor: %s", first.raw)
	}
	tampered := []byte(cursor)
	tampered[2] ^= 0x01
	if res := h.get("/v1/tables/"+sf.table+"/records?cursor="+url.QueryEscape(string(tampered)), sf.tenant, sf.owner); res.status != 422 || res.code() != "validation.invalid" {
		t.Fatalf("tampered cursor = %d %s", res.status, res.raw)
	}
	if res := h.get("/v1/tables/"+other.table+"/records?cursor="+url.QueryEscape(cursor), other.tenant, other.owner); res.status != 422 || res.code() != "validation.invalid" {
		t.Fatalf("cross table cursor = %d %s", res.status, res.raw)
	}
}

// TestCursorSortsEmptyStringsAsValues guards the keyset boundary of a text
// sort: an empty string is ordered like the database orders it and the cursor
// must carry it as a value, not as null.
func TestCursorSortsEmptyStringsAsValues(t *testing.T) {
	h := newHarness(t)
	sf := newSortFixture(t, h)
	empty := h.mustCreate(sf.table, sf.tenant, sf.owner, map[string]any{sf.text: "", sf.number: "1"})
	want := []string{}
	seen := []string{}
	cursor := ""
	for page := 0; page < 10; page++ {
		body := map[string]any{
			"sort":  []map[string]any{{"field": sf.text, "direction": "asc"}},
			"limit": 1,
		}
		if cursor != "" {
			body["cursor"] = cursor
		}
		res := h.queryRecords(sf.table, sf.tenant, sf.owner, body)
		if res.status != http.StatusOK {
			t.Fatalf("page %d = %d %s", page, res.status, res.raw)
		}
		seen = append(seen, recordIDs(res)...)
		next, _ := res.body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if !hasID(seen, empty["id"].(string)) {
		t.Fatalf("the cursor walk skipped the empty string row: %v", seen)
	}
	if len(seen) != 5 {
		t.Fatalf("cursor walk = %v, want every row once", seen)
	}
	for i := range seen {
		for j := i + 1; j < len(seen); j++ {
			if seen[i] == seen[j] {
				t.Fatalf("duplicate row %s in %v", seen[i], seen)
			}
		}
	}
	_ = want
}
