package search_test

import (
	"context"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/query"
)

// benchSearchRows is the table size of the search performance target (spec §7.3).
const benchSearchRows = 100000

// seedSearchPerf loads the benchmark table straight into records and
// record_search: the measurement is the read path, exactly like the aggregate
// benchmark seeds records directly. Every hundredth row carries the term, so a
// search matches 1% of the table.
func seedSearchPerf(tb testing.TB) *harness {
	tb.Helper()
	h := newHarnessTB(tb)
	seed := fmt.Sprintf(benchSearchSeedSQL, benchSearchRows)
	if _, err := h.pool.Exec(context.Background(), seed, h.tenant, h.table, h.title, h.notes); err != nil {
		tb.Fatalf("seed %d records: %v", benchSearchRows, err)
	}
	if _, err := h.pool.Exec(context.Background(), benchSearchIndexSQL, h.table, h.notes); err != nil {
		tb.Fatalf("seed the search index: %v", err)
	}
	if _, err := h.pool.Exec(context.Background(), "UPDATE tables SET record_count=$1 WHERE id=$2", benchSearchRows, h.table); err != nil {
		tb.Fatalf("update record count: %v", err)
	}
	for _, statement := range []string{"ANALYZE records", "ANALYZE record_search", "ANALYZE fields", "ANALYZE tables"} {
		if _, err := h.pool.Exec(context.Background(), statement); err != nil {
			tb.Fatalf("%s: %v", statement, err)
		}
	}
	return h
}

// benchSearchSeedSQL writes the records of the performance table. The id is a
// fixed width text so the id tiebreak and the keyset are stable.
const benchSearchSeedSQL = `INSERT INTO records (id, tenant_id, table_id, data, version, created_at, updated_at)
SELECT 'S' || lpad(i::text, 25, '0'), $1, $2,
       jsonb_build_object($3::text, 'row-' || i,
                          $4::text, CASE WHEN i %% 100 = 0 THEN '报销申请流程' || i ELSE '普通说明' || i END),
       1, now(), now()
FROM generate_series(1, %d) AS i`

// benchSearchIndexSQL writes the derived rows the write path would have written.
const benchSearchIndexSQL = `INSERT INTO record_search (table_id, record_id, field_id, tokens, updated_at)
SELECT table_id, id, $2,
       CASE WHEN data->>$2 LIKE '报销%' THEN '报销 申请 流程' ELSE '普通 说明' END,
       now()
FROM records WHERE table_id = $1`

// searchOnce runs one search of the benchmark term.
func searchOnce(tb testing.TB, h *harness) {
	tb.Helper()
	res, err := h.stack.Runtime.Query.Search(h.ctx(h.admin), h.table, query.SearchQuery{Q: "报销", Limit: 20})
	if err != nil {
		tb.Fatalf("search: %v", err)
	}
	if len(res.Items) != 20 || !res.Truncated {
		tb.Fatalf("search = %d items, truncated %v, want a truncated page of 20", len(res.Items), res.Truncated)
	}
}

// BenchmarkSearch100k measures the single keyword search of the performance
// target under -bench.
func BenchmarkSearch100k(b *testing.B) {
	h := seedSearchPerf(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		searchOnce(b, h)
	}
}

// TestSearch100kP95 keeps the performance target of ticket 17 measured: a single
// keyword over 100k rows must stay under 150 ms at p95. It is gated by ONP_PERF
// because it asserts wall clock, and the normal suite never runs it.
func TestSearch100kP95(t *testing.T) {
	if os.Getenv("ONP_PERF") == "" {
		t.Skip("wall-clock perf check; run with ONP_PERF=1 (make perf)")
	}
	if testing.Short() {
		t.Skip("the 100k row performance check needs the full suite")
	}
	h := seedSearchPerf(t)
	searchOnce(t, h)
	const iterations = 20
	durations := make([]time.Duration, 0, iterations)
	for i := 0; i < iterations; i++ {
		start := time.Now()
		searchOnce(t, h)
		durations = append(durations, time.Since(start))
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95 := durations[(len(durations)*95)/100]
	t.Logf("search 100k p95 = %s (median %s)", p95, durations[len(durations)/2])
	if p95 > 150*time.Millisecond {
		t.Fatalf("search p95 = %s, want at most 150ms", p95)
	}
}
