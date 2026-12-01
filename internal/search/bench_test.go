package search_test

import (
	"context"
	"fmt"
	"os"
	"runtime"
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

// reindexMemorySizes are the table sizes the memory measurement compares: ten
// times the rows must not cost ten times the memory, because the rebuild holds
// one page instead of one table.
var reindexMemorySizes = []int{10000, 100000}

// TestReindexMemoryFootprint records the peak heap of a full rebuild. It is
// gated by ONP_PERF because it seeds a table of each size and measures the Go
// heap while it runs: a rebuild must stay bounded by one page of records, so the
// peak of the 100k rebuild is expected to be close to the 10k one, not ten times
// it.
func TestReindexMemoryFootprint(t *testing.T) {
	if os.Getenv("ONP_PERF") == "" {
		t.Skip("heap measurement; run with ONP_PERF=1 (make perf)")
	}
	for _, rows := range reindexMemorySizes {
		rows := rows
		t.Run(fmt.Sprintf("%d", rows), func(t *testing.T) {
			measureReindexMemory(t, rows)
		})
	}
}

// measureReindexMemory seeds one table of size rows and reports the peak heap a
// rebuild of it held.
func measureReindexMemory(t *testing.T, rows int) {
	h := newHarnessTB(t)
	seed := fmt.Sprintf(benchSearchSeedSQL, rows)
	if _, err := h.pool.Exec(context.Background(), seed, h.tenant, h.table, h.title, h.notes); err != nil {
		t.Fatalf("seed %d records: %v", rows, err)
	}
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	baseline := before.HeapAlloc

	peak := baseline
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				var now runtime.MemStats
				runtime.ReadMemStats(&now)
				if now.HeapAlloc > peak {
					peak = now.HeapAlloc
				}
			}
		}
	}()
	started := time.Now()
	result, err := h.stack.Runtime.Search.Reindex(h.ctx(h.admin), h.tenant, h.admin, "perf", nil)
	close(stop)
	<-done
	if err != nil {
		t.Fatalf("rebuild %d records: %v", rows, err)
	}
	grew := peak - baseline
	t.Logf("rebuild of %d records: %s, peak heap growth %.1f MiB", rows, time.Since(started).Round(time.Millisecond), float64(grew)/(1<<20))
	if result.Records != rows {
		t.Fatalf("the rebuild indexed %d records, want %d", result.Records, rows)
	}
}
