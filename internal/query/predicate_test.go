package query_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/query"
	"github.com/jackc/pgx/v5"
)

// scopedReader creates a user that may read and create records of the table but
// only inside the rows it created itself.
func scopedReader(t *testing.T, h *harness, f fixture) (string, string) {
	t.Helper()
	reader := h.user(f.tenant, "member-"+testIDs.New())
	creator := systemField(t, h, f, fieldtype.CreatedBy)
	h.scopedRole(f.tenant, f.owner, f.app, f.table, reader,
		map[string][]string{"record": {"read", "create"}},
		map[string]any{"field": creator, "op": "eq", "value": reader},
		nil)
	return reader, creator
}

// TestRowPredicateAndFilterIntersect pins the AND between the stored predicate
// and the caller filter: neither can override the other.
func TestRowPredicateAndFilterIntersect(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	reader, _ := scopedReader(t, h, f)

	mineOne := h.mustCreate(f.table, f.tenant, reader, map[string]any{f.primary: "mine-one"})
	mineTwo := h.mustCreate(f.table, f.tenant, reader, map[string]any{f.primary: "mine-two"})
	h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "other-one"})
	h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "other-two"})
	want := []string{mineOne["id"].(string), mineTwo["id"].(string)}

	list := h.get("/v1/tables/"+f.table+"/records?limit=100", f.tenant, reader)
	if got := recordIDs(list); !sameIDs(got, want) {
		t.Fatalf("list = %v, want %v", got, want)
	}
	if total, _ := list.body["total"].(float64); int(total) != 2 {
		t.Fatalf("total must count the predicate, got %v", list.body["total"])
	}

	// A filter that matches every row still returns only the scoped ones.
	filtered := h.queryRecords(f.table, f.tenant, reader, map[string]any{
		"filter": map[string]any{"field": f.primary, "op": "is_not_empty"},
		"limit":  100,
	})
	if got := recordIDs(filtered); !sameIDs(got, want) {
		t.Fatalf("filtered = %v, want %v", got, want)
	}

	// A filter written to reach outside the scope cannot.
	escape := h.queryRecords(f.table, f.tenant, reader, map[string]any{
		"filter": map[string]any{"or": []any{
			map[string]any{"field": f.primary, "op": "eq", "value": "other-one"},
			map[string]any{"field": f.primary, "op": "eq", "value": "mine-one"},
		}},
		"limit": 100,
	})
	if got := recordIDs(escape); !sameIDs(got, []string{want[0]}) {
		t.Fatalf("escape attempt = %v", got)
	}
}

// TestPaginationCannotBypassThePredicate varies every pagination parameter and
// keeps the scoped rows the only visible ones.
func TestPaginationCannotBypassThePredicate(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	reader, _ := scopedReader(t, h, f)
	mine := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		record := h.mustCreate(f.table, f.tenant, reader, map[string]any{f.primary: "mine-" + strconvItoa(i)})
		mine = append(mine, record["id"].(string))
	}
	for i := 0; i < 5; i++ {
		h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "other-" + strconvItoa(i)})
	}

	paths := []string{
		"/v1/tables/" + f.table + "/records",
		"/v1/tables/" + f.table + "/records?limit=1",
		"/v1/tables/" + f.table + "/records?limit=1&offset=1",
		"/v1/tables/" + f.table + "/records?limit=1&offset=2",
		"/v1/tables/" + f.table + "/records?limit=100&offset=0",
	}
	for _, path := range paths {
		res := h.get(path, f.tenant, reader)
		if res.status != http.StatusOK {
			t.Fatalf("%s = %d %s", path, res.status, res.raw)
		}
		for _, id := range recordIDs(res) {
			if !hasID(mine, id) {
				t.Fatalf("%s leaked %s: %s", path, id, res.raw)
			}
		}
		if total, _ := res.body["total"].(float64); int(total) != 3 {
			t.Fatalf("%s total = %v", path, res.body["total"])
		}
	}

	// A sort and an explicit field selection change nothing either.
	sorted := h.queryRecords(f.table, f.tenant, reader, map[string]any{
		"sort":  []map[string]any{{"field": f.primary, "direction": "desc"}},
		"limit": 100,
	})
	if got := recordIDs(sorted); !sameIDs(got, []string{mine[2], mine[1], mine[0]}) {
		t.Fatalf("sorted scoped rows = %v", got)
	}

	// The cursor walk stays inside the scope as well.
	cursor := ""
	for page := 0; page < 10; page++ {
		path := "/v1/tables/" + f.table + "/records?limit=1"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		res := h.get(path, f.tenant, reader)
		for _, id := range recordIDs(res) {
			if !hasID(mine, id) {
				t.Fatalf("cursor page leaked %s", id)
			}
		}
		next, _ := res.body["next_cursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
}

// TestFilterAndSortOnUnreadableFieldsAreForbidden keeps the probes uniform: a
// filter or sort reference to a field the caller cannot read is the same 403 as
// an unknown field.
func TestFilterAndSortOnUnreadableFieldsAreForbidden(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	secret := h.addField(f.tenant, f.owner, f.table, data.FieldInput{Name: "secret", Type: fieldtype.Text})
	reader := h.user(f.tenant, "limited-"+testIDs.New())
	h.scopedRole(f.tenant, f.owner, f.app, f.table, reader,
		map[string][]string{"record": {"read"}}, nil,
		map[string]any{secret.ID: map[string]any{"read": false}})
	record := h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "alpha", secret.ID: "classified"})
	_ = record

	for _, body := range []map[string]any{
		{"filter": map[string]any{"field": secret.ID, "op": "eq", "value": "classified"}},
		{"sort": []map[string]any{{"field": secret.ID, "direction": "asc"}}},
		{"fields": []string{secret.ID}},
	} {
		res := h.queryRecords(f.table, f.tenant, reader, body)
		if res.status != 403 || res.code() != "field.forbidden" {
			t.Fatalf("unreadable reference %v = %d %s", body, res.status, res.raw)
		}
	}

	list := h.get("/v1/tables/"+f.table+"/records", f.tenant, reader)
	if list.status != http.StatusOK {
		t.Fatalf("list = %d %s", list.status, list.raw)
	}
	if _, leaked := dataOf(list.item(0))[secret.ID]; leaked {
		t.Fatalf("list leaked an unreadable field: %s", list.raw)
	}
	if omitted := stringsOf(list.item(0)["fields_omitted"]); len(omitted) != 1 || omitted[0] != secret.ID {
		t.Fatalf("list fields_omitted = %v", list.item(0)["fields_omitted"])
	}
}

// TestQueryBodyAndQueryStringDoNotMix keeps duplicated pagination parameters at
// 422 instead of silently picking one.
func TestQueryBodyAndQueryStringDoNotMix(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 2)

	res := h.do(request{method: http.MethodPost,
		path:   "/v1/tables/" + f.table + "/records:query?limit=1",
		body:   map[string]any{"limit": 2},
		tenant: f.tenant, user: f.owner,
	})
	if res.status != 422 || res.code() != "validation.invalid" {
		t.Fatalf("duplicate limit = %d %s", res.status, res.raw)
	}
	// A single source is accepted.
	if res := h.get("/v1/tables/"+f.table+"/records?limit=1", f.tenant, f.owner); res.status != http.StatusOK {
		t.Fatalf("list with limit = %d %s", res.status, res.raw)
	}
}

// TestSortOfAnUnindexedFieldLogsADegradation keeps a slow sort visible.
func TestSortOfAnUnindexedFieldLogsADegradation(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 2)
	res := h.queryRecords(f.table, f.tenant, f.owner, map[string]any{
		"sort": []map[string]any{{"field": f.primary, "direction": "asc"}},
	})
	if res.status != http.StatusOK {
		t.Fatalf("sorted query = %d %s", res.status, res.raw)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "unindexed") {
		t.Fatalf("sorting an unindexed field must be logged, logs = %s", logs)
	}
}

// TestSnapshotPageReadsOneConsistentSnapshot pins the sequence handed to the
// collaboration slice: it matches the rows the same snapshot sees and a write
// committed afterwards is invisible to it.
func TestSnapshotPageReadsOneConsistentSnapshot(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 3)
	seqBefore := h.tableSeq(f.table)

	ctx := h.ctx(f.tenant, f.owner)
	tx, err := h.pool.BeginTx(context.Background(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatalf("begin snapshot: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var visible int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM records WHERE table_id=$1", f.table).Scan(&visible); err != nil {
		t.Fatalf("warm the snapshot: %v", err)
	}
	if visible != 3 {
		t.Fatalf("snapshot sees %d rows", visible)
	}

	h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "after"})
	seqAfter := h.tableSeq(f.table)

	snap, err := h.query.SnapshotPage(ctx, tx, data.Table{ID: f.table, TenantID: f.tenant}, query.Request{Limit: 100})
	if err != nil {
		t.Fatalf("snapshot page: %v", err)
	}
	if len(snap.Items) != 3 {
		t.Fatalf("snapshot rows = %d, want the 3 rows of the snapshot", len(snap.Items))
	}
	if snap.Seq != seqBefore {
		t.Fatalf("snapshot seq = %d, want %d", snap.Seq, seqBefore)
	}
	if seqAfter == seqBefore {
		t.Fatalf("the committed write must advance the table sequence")
	}

	// The snapshot neither advances the sequence nor appends operations.
	operations := h.operationCount(f.table)
	if _, err := h.query.SnapshotPage(ctx, tx, data.Table{ID: f.table, TenantID: f.tenant}, query.Request{Limit: 2, Offset: intPtr(1)}); err != nil {
		t.Fatalf("second snapshot page: %v", err)
	}
	if got := h.tableSeq(f.table); got != seqAfter {
		t.Fatalf("a snapshot must not write: seq %d, want %d", got, seqAfter)
	}
	if got := h.operationCount(f.table); got != operations {
		t.Fatalf("a snapshot must not append operations")
	}
}

// TestSnapshotPageStaysInsideTheTenant keeps a foreign table at 404.
func TestSnapshotPageStaysInsideTheTenant(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	seedRecords(t, h, f, 1)
	ctx := h.ctx(f.tenant, f.owner)
	tx, err := h.pool.BeginTx(context.Background(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	otherTenant := h.tenant("other-" + testIDs.New())
	_, err = h.query.SnapshotPage(ctx, tx, data.Table{ID: f.table, TenantID: otherTenant}, query.Request{Limit: 10})
	if err == nil {
		t.Fatalf("a table of another tenant must not be readable")
	}
	typed, ok := errs.As(err)
	if !ok || typed.Status != http.StatusNotFound {
		t.Fatalf("cross tenant snapshot = %v", err)
	}
}

func intPtr(value int) *int { return &value }

// TestFilterAndPredicateKeepTheirOwnParameters pins the shared scope compiler:
// the caller filter and the stored row predicate are compiled separately, so
// joining them must not let one comparison reuse the other's parameter.
func TestFilterAndPredicateKeepTheirOwnParameters(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	reader, _ := scopedReader(t, h, f)
	mine := h.mustCreate(f.table, f.tenant, reader, map[string]any{f.primary: "alpha"})
	h.mustCreate(f.table, f.tenant, reader, map[string]any{f.primary: "beta"})
	h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "alpha"})

	res := h.queryRecords(f.table, f.tenant, reader, map[string]any{
		"filter": map[string]any{"field": f.primary, "op": "eq", "value": "alpha"},
		"limit":  100,
	})
	if res.status != http.StatusOK {
		t.Fatalf("query = %d %s", res.status, res.raw)
	}
	if got := recordIDs(res); !sameIDs(got, []string{mine["id"].(string)}) {
		t.Fatalf("filtered scoped rows = %v, want only the reader's alpha row: %s", got, res.raw)
	}
}
