package query_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/query"
)

// benchRows is the size of the seeded table of the performance checks.
const benchRows = 100000

// perfFixture is a 100k row table seeded straight into records so the
// benchmarks measure the read path and not the write path.
type perfFixture struct {
	harness
	service *query.Service
	ctx     context.Context
	tenant  string

	table  string
	title  string
	number string
	date   string
	choice string
	cursor string
}

func seedPerfTable(tb testing.TB) perfFixture {
	tb.Helper()
	h := newHarness(tb)
	tenantID := h.tenant("perf-" + testIDs.New())
	owner := h.user(tenantID, "perf-"+testIDs.New())
	_, tableID := h.newApp(tenantID, owner, "Perf"+testIDs.New())
	primary := h.primaryField(tenantID, owner, tableID)
	number := h.addField(tenantID, owner, tableID, data.FieldInput{Name: "n", Type: fieldtype.Number, Property: map[string]any{"precision": 2}})
	date := h.addField(tenantID, owner, tableID, data.FieldInput{Name: "d", Type: fieldtype.Date})
	choice := h.addField(tenantID, owner, tableID, data.FieldInput{
		Name: "s", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "opt-a", Name: "A"}, {ID: "opt-b", Name: "B"}},
	})
	seed := fmt.Sprintf(seedSQL, benchRows)
	if _, err := h.pool.Exec(context.Background(), seed,
		tenantID, tableID, primary.ID, number.ID, date.ID, choice.ID); err != nil {
		tb.Fatalf("seed %d records: %v", benchRows, err)
	}
	if _, err := h.pool.Exec(context.Background(), "UPDATE tables SET record_count=$1 WHERE id=$2", benchRows, tableID); err != nil {
		tb.Fatalf("update record count: %v", err)
	}
	// A bulk load leaves the planner with stale statistics; production relies on
	// autovacuum for this, the benchmark helper does it explicitly.
	if _, err := h.pool.Exec(context.Background(), "ANALYZE records"); err != nil {
		tb.Fatalf("analyze records: %v", err)
	}
	fx := perfFixture{
		harness: *h, service: h.query, ctx: h.ctx(tenantID, owner), tenant: tenantID,
		table: tableID, title: primary.ID, number: number.ID, date: date.ID, choice: choice.ID,
	}
	first, err := h.query.Page(fx.ctx, tableID, query.Request{Limit: 100})
	if err != nil {
		tb.Fatalf("first page: %v", err)
	}
	if len(first.Items) != 100 || first.NextCursor == "" {
		tb.Fatalf("first page = %d rows, cursor %q", len(first.Items), first.NextCursor)
	}
	fx.cursor = first.NextCursor
	return fx
}

// seedSQL inserts the benchmark rows in one statement: the id is a fixed width
// text so the id tiebreak is stable, the number is stored as a JSON string (the
// transport form of the write path) and the choice alternates between the two
// options.
const seedSQL = `INSERT INTO records (id, tenant_id, table_id, data, version, created_at, updated_at)
SELECT 'R' || lpad(i::text, 25, '0'), $1, $2,
       jsonb_build_object($3::text, 'row-' || i,
                          $4::text, to_jsonb((i %% 1000)::text),
                          $5::text, to_jsonb(to_char(date '2025-01-01' + (i %% 365), 'YYYY-MM-DD')),
                          $6::text, to_jsonb(CASE WHEN i %% 2 = 0 THEN 'opt-a' ELSE 'opt-b' END)),
       1, now(), now()
FROM generate_series(1, %d) AS i`

// nestedFilter is the 2-3 level filter of the benchmark: a range on the indexed
// number field, then an or of two indexed equality tests.
func (f perfFixture) nestedFilter() map[string]any {
	return map[string]any{"and": []any{
		map[string]any{"field": f.number, "op": "gte", "value": 100},
		map[string]any{"field": f.number, "op": "lte", "value": 149},
		map[string]any{"or": []any{
			map[string]any{"field": f.choice, "op": "eq", "value": "opt-a"},
			map[string]any{"field": f.choice, "op": "eq", "value": "opt-b"},
		}},
	}}
}

// BenchmarkRecordList100k measures the unfiltered list with its total count.
func BenchmarkRecordList100k(b *testing.B) {
	fx := seedPerfTable(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page, err := fx.service.Page(fx.ctx, fx.table, query.Request{Limit: 100})
		if err != nil || len(page.Items) != 100 || page.Total == nil || *page.Total != benchRows {
			b.Fatalf("list page = %d rows, total %v, err %v", len(page.Items), page.Total, err)
		}
	}
}

// BenchmarkRecordQueryNested measures a three level filter sorted by an indexed
// field.
func BenchmarkRecordQueryNested(b *testing.B) {
	fx := seedPerfTable(b)
	req := query.Request{
		Filter: fx.nestedFilter(),
		Sort:   []query.SortKey{{Field: fx.number, Direction: "desc"}},
		Limit:  100,
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page, err := fx.service.Page(fx.ctx, fx.table, req)
		if err != nil || len(page.Items) != 100 {
			b.Fatalf("nested query = %d rows, err %v", len(page.Items), err)
		}
	}
}

// BenchmarkCursorPage measures the keyset page the clients walk with.
func BenchmarkCursorPage(b *testing.B) {
	fx := seedPerfTable(b)
	req := query.Request{Limit: 100, Cursor: fx.cursor}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		page, err := fx.service.Page(fx.ctx, fx.table, req)
		if err != nil || len(page.Items) != 100 || page.Total != nil {
			b.Fatalf("cursor page = %d rows, total %v, err %v", len(page.Items), page.Total, err)
		}
	}
}

// TestRecordQuery100kP95 keeps the performance target of ticket 08 measured: the
// 100k row list, nested query and cursor page must stay under 200 ms at p95.
// The test is skipped in -short mode; the benchmarks above report the same
// paths under -bench.
func TestRecordQuery100kP95(t *testing.T) {
	if testing.Short() {
		t.Skip("the 100k row performance check needs the full suite")
	}
	fx := seedPerfTable(t)
	const iterations = 20
	shapes := []struct {
		name string
		req  query.Request
	}{
		{"list", query.Request{Limit: 100}},
		{"nested", query.Request{Filter: fx.nestedFilter(), Sort: []query.SortKey{{Field: fx.number, Direction: "desc"}}, Limit: 100}},
		{"cursor", query.Request{Limit: 100, Cursor: fx.cursor}},
	}
	for _, shape := range shapes {
		durations := make([]time.Duration, 0, iterations)
		for i := 0; i < iterations; i++ {
			start := time.Now()
			if _, err := fx.service.Page(fx.ctx, fx.table, shape.req); err != nil {
				t.Fatalf("%s: %v", shape.name, err)
			}
			durations = append(durations, time.Since(start))
		}
		sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
		p95 := durations[(len(durations)*95)/100]
		t.Logf("%s p95 = %s (median %s)", shape.name, p95, durations[len(durations)/2])
		if p95 > 200*time.Millisecond {
			t.Fatalf("%s p95 = %s, want at most 200ms", shape.name, p95)
		}
	}
}

// aggregateRequest is the two dimension aggregate of the performance target:
// the select stage and the date, a row count and the sum of the number field.
func (f perfFixture) aggregateRequest() query.AggregateRequest {
	return query.AggregateRequest{
		GroupBy: []string{f.choice, f.date},
		Metrics: []query.Metric{{Fn: "count"}, {Field: f.number, Fn: "sum"}},
	}
}

// aggregateBuckets is the number of buckets the seeded table has: two stages
// times the 365 days the seed spreads over.
const aggregateBuckets = 2 * 365

// BenchmarkAggregate100k measures the two dimension aggregate over 100k rows.
func BenchmarkAggregate100k(b *testing.B) {
	fx := seedPerfTable(b)
	req := fx.aggregateRequest()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := fx.service.Aggregate(fx.ctx, fx.table, req)
		if err != nil || len(res.Buckets) != aggregateBuckets || res.Truncated {
			b.Fatalf("aggregate = %d buckets, truncated %v, err %v", len(res.Buckets), res.Truncated, err)
		}
	}
}

// TestAggregate100kP95 keeps the performance target of ticket 03 measured: the
// two dimension aggregate over 100k rows must stay under 400 ms at p95. The
// benchmark above reports the same path under -bench.
func TestAggregate100kP95(t *testing.T) {
	if os.Getenv("ONP_PERF") == "" {
		t.Skip("wall-clock perf check; run with ONP_PERF=1 (make perf)")
	}
	if testing.Short() {
		t.Skip("the 100k row performance check needs the full suite")
	}
	fx := seedPerfTable(t)
	req := fx.aggregateRequest()
	// The seed writes (i % 1000) as the number over 100k rows, so every residue
	// appears 100 times: the buckets must add up to 100 * sum(0..999) and to the
	// row count, which is the hand tally the performance run is checked against.
	res, err := fx.service.Aggregate(fx.ctx, fx.table, req)
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	totalCount := 0
	totalSum := 0.0
	for _, bucket := range res.Buckets {
		value, ok := bucket.Metrics["count"].(int64)
		if !ok {
			t.Fatalf("count = %v, want an integer", bucket.Metrics["count"])
		}
		totalCount += int(value)
		raw, ok := bucket.Metrics["sum:"+fx.number].(json.Number)
		if !ok {
			t.Fatalf("sum = %v, want a decimal number", bucket.Metrics["sum:"+fx.number])
		}
		parsed, err := strconv.ParseFloat(raw.String(), 64)
		if err != nil {
			t.Fatalf("sum %q: %v", raw.String(), err)
		}
		totalSum += parsed
	}
	if totalCount != benchRows || totalSum != 100*499500 {
		t.Fatalf("buckets add up to %d rows and %v, want %d and %d", totalCount, totalSum, benchRows, 100*499500)
	}
	const iterations = 20
	durations := make([]time.Duration, 0, iterations)
	for i := 0; i < iterations; i++ {
		start := time.Now()
		res, err := fx.service.Aggregate(fx.ctx, fx.table, req)
		if err != nil || len(res.Buckets) != aggregateBuckets {
			t.Fatalf("aggregate = %d buckets, err %v", len(res.Buckets), err)
		}
		durations = append(durations, time.Since(start))
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95 := durations[(len(durations)*95)/100]
	t.Logf("aggregate 2dim p95 = %s (median %s)", p95, durations[len(durations)/2])
	if p95 > 400*time.Millisecond {
		t.Fatalf("aggregate p95 = %s, want at most 400ms", p95)
	}
}
