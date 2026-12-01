package query_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/query"
)

// aggregateField adds one field to the fixture table and returns its id.
func aggregateField(t *testing.T, h *harness, f fixture, in data.FieldInput) string {
	t.Helper()
	return h.addField(f.tenant, f.owner, f.table, in).ID
}

// aggregate posts one aggregate request.
func (h *harness) aggregate(tableID, tenant, user string, body map[string]any) apiResponse {
	return h.do(request{method: http.MethodPost, path: "/v1/tables/" + tableID + "/records:aggregate",
		body: body, tenant: tenant, user: user})
}

// aggregateFixture is one table with the four fields the aggregate cases group
// and measure: a single select stage, a date, a number amount and a multi
// select tag.
type aggregateFixture struct {
	fixture
	stage  string
	day    string
	amount string
	tags   string
}

func newAggregateFixture(t *testing.T, h *harness) aggregateFixture {
	t.Helper()
	f := newFixture(t, h)
	stage := aggregateField(t, h, f, data.FieldInput{
		Name: "stage", Type: fieldtype.SingleSelect,
		Options: []fieldtype.Option{{ID: "opt-a", Name: "A"}, {ID: "opt-b", Name: "B"}},
	})
	day := aggregateField(t, h, f, data.FieldInput{Name: "day", Type: fieldtype.Date})
	amount := aggregateField(t, h, f, data.FieldInput{Name: "amount", Type: fieldtype.Number, Property: map[string]any{"precision": 2}})
	tags := aggregateField(t, h, f, data.FieldInput{
		Name: "tags", Type: fieldtype.MultiSelect,
		Options: []fieldtype.Option{{ID: "t-x", Name: "X"}, {ID: "t-y", Name: "Y"}},
	})
	return aggregateFixture{fixture: f, stage: stage, day: day, amount: amount, tags: tags}
}

// TestAggregateGroupsByTwoDimensions pins the core aggregate path: two group
// dimensions, a field-less count and a numeric sum, all matching a hand tally.
func TestAggregateGroupsByTwoDimensions(t *testing.T) {
	h := newHarness(t)
	f := newAggregateFixture(t, h)
	rows := []struct {
		stage, day, amount string
	}{
		{"opt-a", "2025-01-01", "10"},
		{"opt-a", "2025-01-01", "15"},
		{"opt-b", "2025-01-01", "7"},
		{"opt-a", "2025-01-02", "3"},
	}
	for index, row := range rows {
		h.mustCreate(f.table, f.tenant, f.owner, map[string]any{
			f.primary: "row-" + strconvItoa(index),
			f.stage:   row.stage,
			f.day:     row.day,
			f.amount:  row.amount,
		})
	}

	res := h.aggregate(f.table, f.tenant, f.owner, map[string]any{
		"group_by": []string{f.stage, f.day},
		"metrics": []map[string]any{
			{"fn": "count"},
			{"field": f.amount, "fn": "sum"},
		},
	})
	if res.status != http.StatusOK {
		t.Fatalf("aggregate = %d %s logs=%s", res.status, res.raw, h.logs.String())
	}
	if truncated, _ := res.body["truncated"].(bool); truncated {
		t.Fatalf("four rows must not truncate: %s", res.raw)
	}
	buckets, _ := res.body["buckets"].([]any)
	if len(buckets) != 3 {
		t.Fatalf("buckets = %d, want 3: %s", len(buckets), res.raw)
	}
	want := []struct {
		stage, day string
		count      float64
		sum        float64
	}{
		{"opt-a", "2025-01-01", 2, 25},
		{"opt-a", "2025-01-02", 1, 3},
		{"opt-b", "2025-01-01", 1, 7},
	}
	for index, expected := range want {
		bucket, _ := buckets[index].(map[string]any)
		key, _ := bucket["key"].(map[string]any)
		if key[f.stage] != expected.stage || key[f.day] != expected.day {
			t.Fatalf("bucket %d key = %v, want %s/%s: %s", index, key, expected.stage, expected.day, res.raw)
		}
		metrics, _ := bucket["metrics"].(map[string]any)
		if got, _ := metrics["count"].(float64); got != expected.count {
			t.Fatalf("bucket %d count = %v, want %v: %s", index, metrics["count"], expected.count, res.raw)
		}
		if got, _ := metrics["sum:"+f.amount].(float64); got != expected.sum {
			t.Fatalf("bucket %d sum = %v, want %v: %s", index, metrics["sum:"+f.amount], expected.sum, res.raw)
		}
	}
}

// TestAggregateStaysInsideTheRowPredicate pins the correctness anchor of the
// summary path: the stored row predicate is ANDed onto the aggregate, so hidden
// rows never reach a count or a sum.
func TestAggregateStaysInsideTheRowPredicate(t *testing.T) {
	h := newHarness(t)
	f := newAggregateFixture(t, h)
	reader, _ := scopedReader(t, h, f.fixture)
	// Two rows the reader may see, three it may not.
	for index, amount := range []string{"10", "15"} {
		h.mustCreate(f.table, f.tenant, reader, map[string]any{
			f.primary: "mine-" + strconvItoa(index), f.stage: "opt-a", f.amount: amount,
		})
	}
	for index, amount := range []string{"1000", "2000", "3000"} {
		h.mustCreate(f.table, f.tenant, f.owner, map[string]any{
			f.primary: "other-" + strconvItoa(index), f.stage: "opt-b", f.amount: amount,
		})
	}

	res := h.aggregate(f.table, f.tenant, reader, map[string]any{
		"group_by": []string{f.stage},
		"metrics": []map[string]any{
			{"fn": "count"},
			{"field": f.amount, "fn": "sum"},
		},
	})
	if res.status != http.StatusOK {
		t.Fatalf("aggregate = %d %s", res.status, res.raw)
	}
	buckets, _ := res.body["buckets"].([]any)
	if len(buckets) != 1 {
		t.Fatalf("buckets = %d, want only the visible group: %s", len(buckets), res.raw)
	}
	bucket, _ := buckets[0].(map[string]any)
	key, _ := bucket["key"].(map[string]any)
	if key[f.stage] != "opt-a" {
		t.Fatalf("visible key = %v, want the reader's stage", key)
	}
	metrics, _ := bucket["metrics"].(map[string]any)
	if got, _ := metrics["count"].(float64); got != 2 {
		t.Fatalf("count = %v, want the 2 visible rows: %s", metrics["count"], res.raw)
	}
	if got, _ := metrics["sum:"+f.amount].(float64); got != 25 {
		t.Fatalf("sum = %v, want 25 over the visible rows: %s", metrics["sum:"+f.amount], res.raw)
	}
}

// TestAggregateRejectsUnreadableFields keeps field permissions in force on every
// member of the request: group dimension, metric and filter.
func TestAggregateRejectsUnreadableFields(t *testing.T) {
	h := newHarness(t)
	f := newAggregateFixture(t, h)
	secret := aggregateField(t, h, f.fixture, data.FieldInput{Name: "secret", Type: fieldtype.Text})
	reader := h.user(f.tenant, "limited-"+testIDs.New())
	h.scopedRole(f.tenant, f.owner, f.app, f.table, reader,
		map[string][]string{"record": {"read"}}, nil,
		map[string]any{secret: map[string]any{"read": false}})
	h.mustCreate(f.table, f.tenant, f.owner, map[string]any{
		f.primary: "alpha", f.stage: "opt-a", f.amount: "10", secret: "classified",
	})

	for _, body := range []map[string]any{
		{"group_by": []string{secret}, "metrics": []map[string]any{{"fn": "count"}}},
		{"metrics": []map[string]any{{"field": secret, "fn": "count"}}},
		{"filter": map[string]any{"field": secret, "op": "eq", "value": "classified"},
			"metrics": []map[string]any{{"fn": "count"}}},
	} {
		res := h.aggregate(f.table, f.tenant, reader, body)
		if res.status != http.StatusForbidden || res.code() != "field.forbidden" {
			t.Fatalf("unreadable aggregate reference %v = %d %s", body, res.status, res.raw)
		}
	}
}

// TestAggregateValidationErrors pins every refusal shape of the endpoint: the
// group cap, an unknown field, an unsupported function, an unsupported group
// type, a numeric metric on a non-number field and a body without metrics.
func TestAggregateValidationErrors(t *testing.T) {
	h := newHarness(t)
	f := newAggregateFixture(t, h)
	h.mustCreate(f.table, f.tenant, f.owner, map[string]any{
		f.primary: "alpha", f.stage: "opt-a", f.amount: "10",
	})
	unknown := testIDs.New()
	count := map[string]any{"fn": "count"}
	cases := []struct {
		name   string
		body   map[string]any
		status int
		code   string
	}{
		{"three group dimensions", map[string]any{
			"group_by": []string{f.stage, f.day, f.tags}, "metrics": []map[string]any{count}},
			422, "validation.invalid"},
		{"unknown field", map[string]any{
			"group_by": []string{unknown}, "metrics": []map[string]any{count}},
			422, "validation.invalid"},
		{"malformed field id", map[string]any{
			"metrics": []map[string]any{{"field": "nope", "fn": "count"}}},
			422, "validation.invalid"},
		{"unsupported function", map[string]any{
			"metrics": []map[string]any{{"field": f.amount, "fn": "median"}}},
			422, "validation.aggregate_not_supported"},
		{"number group dimension", map[string]any{
			"group_by": []string{f.amount}, "metrics": []map[string]any{count}},
			422, "validation.aggregate_not_supported"},
		{"sum of a text field", map[string]any{
			"metrics": []map[string]any{{"field": f.primary, "fn": "sum"}}},
			422, "validation.aggregate_not_supported"},
		{"sum without a field", map[string]any{
			"metrics": []map[string]any{{"fn": "sum"}}},
			422, "validation.invalid"},
		{"no metrics", map[string]any{"group_by": []string{f.stage}},
			422, "validation.invalid"},
		{"duplicate metric", map[string]any{
			"metrics": []map[string]any{count, count}},
			422, "validation.invalid"},
	}
	for _, tc := range cases {
		res := h.aggregate(f.table, f.tenant, f.owner, tc.body)
		if res.status != tc.status || res.code() != tc.code {
			t.Fatalf("%s = %d %s, want %d %s", tc.name, res.status, res.raw, tc.status, tc.code)
		}
	}
}

// TestAggregateNullAndEmptySemantics pins the deterministic answers of the edge
// shapes: an empty scope, a null group key and metrics that skip null values.
func TestAggregateNullAndEmptySemantics(t *testing.T) {
	h := newHarness(t)
	f := newAggregateFixture(t, h)

	// An empty table still answers one bucket for a field-less count.
	empty := h.aggregate(f.table, f.tenant, f.owner, map[string]any{
		"metrics": []map[string]any{{"fn": "count"}},
	})
	if empty.status != http.StatusOK {
		t.Fatalf("empty aggregate = %d %s", empty.status, empty.raw)
	}
	buckets, _ := empty.body["buckets"].([]any)
	if len(buckets) != 1 {
		t.Fatalf("empty table buckets = %d, want one: %s", len(buckets), empty.raw)
	}
	bucket, _ := buckets[0].(map[string]any)
	if key, _ := bucket["key"].(map[string]any); len(key) != 0 {
		t.Fatalf("an ungrouped bucket key = %v, want {}", bucket["key"])
	}
	if metrics, _ := bucket["metrics"].(map[string]any); metrics["count"].(float64) != 0 {
		t.Fatalf("empty table count = %v, want 0: %s", bucket["metrics"], empty.raw)
	}

	// A grouped aggregate over an empty table has no bucket at all.
	grouped := h.aggregate(f.table, f.tenant, f.owner, map[string]any{
		"group_by": []string{f.stage}, "metrics": []map[string]any{{"fn": "count"}},
	})
	if got, _ := grouped.body["buckets"].([]any); len(got) != 0 {
		t.Fatalf("grouped empty table buckets = %d, want none: %s", len(got), grouped.raw)
	}

	// Rows without the group key form their own bucket; the numeric metrics skip
	// the rows that carry no value.
	h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "null-key"})
	h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "with-key", f.stage: "opt-a", f.amount: "10"})
	h.mustCreate(f.table, f.tenant, f.owner, map[string]any{f.primary: "second", f.stage: "opt-a", f.amount: "20"})
	res := h.aggregate(f.table, f.tenant, f.owner, map[string]any{
		"group_by": []string{f.stage},
		"metrics": []map[string]any{
			{"fn": "count"},
			{"field": f.amount, "fn": "count"},
			{"field": f.amount, "fn": "sum"},
			{"field": f.amount, "fn": "avg"},
			{"field": f.amount, "fn": "min"},
			{"field": f.amount, "fn": "max"},
		},
	})
	if res.status != http.StatusOK {
		t.Fatalf("null key aggregate = %d %s", res.status, res.raw)
	}
	shape, _ := res.body["buckets"].([]any)
	if len(shape) != 2 {
		t.Fatalf("buckets = %d, want opt-a and the null key: %s", len(shape), res.raw)
	}
	// Ordering is ascending with nulls last.
	optBucket, _ := shape[0].(map[string]any)
	nullBucket, _ := shape[1].(map[string]any)
	optKey, _ := optBucket["key"].(map[string]any)
	if optKey[f.stage] != "opt-a" {
		t.Fatalf("first bucket key = %v", optKey)
	}
	nullKey, _ := nullBucket["key"].(map[string]any)
	if value, present := nullKey[f.stage]; !present || value != nil {
		t.Fatalf("null group key = %v, want the field mapped to null", nullKey)
	}
	optMetrics, _ := optBucket["metrics"].(map[string]any)
	if got, _ := optMetrics["count"].(float64); got != 2 {
		t.Fatalf("opt-a count = %v, want 2", optMetrics["count"])
	}
	if got, _ := optMetrics["count:"+f.amount].(float64); got != 2 {
		t.Fatalf("opt-a field count = %v, want 2", optMetrics["count:"+f.amount])
	}
	for key, want := range map[string]float64{
		"sum:" + f.amount: 30,
		"avg:" + f.amount: 15,
		"min:" + f.amount: 10,
		"max:" + f.amount: 20,
	} {
		if got, _ := optMetrics[key].(float64); got != want {
			t.Fatalf("opt-a %s = %v, want %v: %s", key, optMetrics[key], want, res.raw)
		}
	}
	nullMetrics, _ := nullBucket["metrics"].(map[string]any)
	if got, _ := nullMetrics["count"].(float64); got != 1 {
		t.Fatalf("null bucket count = %v, want 1", nullMetrics["count"])
	}
	if got, _ := nullMetrics["count:"+f.amount].(float64); got != 0 {
		t.Fatalf("null bucket field count = %v, want 0", nullMetrics["count:"+f.amount])
	}
	for _, key := range []string{"sum:" + f.amount, "avg:" + f.amount, "min:" + f.amount, "max:" + f.amount} {
		if value, present := nullMetrics[key]; !present || value != nil {
			t.Fatalf("null bucket %s = %v, want null", key, nullMetrics[key])
		}
	}
}

// TestAggregateGroupsMultiValueFieldsByStoredValue pins the multi-value rule: the
// group key is the whole stored value, not one of its members.
func TestAggregateGroupsMultiValueFieldsByStoredValue(t *testing.T) {
	h := newHarness(t)
	f := newAggregateFixture(t, h)
	for index, tags := range [][]string{{"t-x"}, {"t-x"}, {"t-x", "t-y"}} {
		h.mustCreate(f.table, f.tenant, f.owner, map[string]any{
			f.primary: "row-" + strconvItoa(index), f.tags: tags,
		})
	}
	res := h.aggregate(f.table, f.tenant, f.owner, map[string]any{
		"group_by": []string{f.tags}, "metrics": []map[string]any{{"fn": "count"}},
	})
	if res.status != http.StatusOK {
		t.Fatalf("multi value aggregate = %d %s", res.status, res.raw)
	}
	all, _ := res.body["buckets"].([]any)
	if len(all) != 2 {
		t.Fatalf("buckets = %d, want one per stored value: %s", len(all), res.raw)
	}
	want := []struct {
		tags  []string
		count float64
	}{
		{[]string{"t-x"}, 2},
		{[]string{"t-x", "t-y"}, 1},
	}
	for index, expected := range want {
		bucket, _ := all[index].(map[string]any)
		key, _ := bucket["key"].(map[string]any)
		if got := stringsOf(key[f.tags]); !sameIDs(got, expected.tags) {
			t.Fatalf("bucket %d key = %v, want %v: %s", index, key[f.tags], expected.tags, res.raw)
		}
		metrics, _ := bucket["metrics"].(map[string]any)
		if got, _ := metrics["count"].(float64); got != expected.count {
			t.Fatalf("bucket %d count = %v, want %v", index, metrics["count"], expected.count)
		}
	}
}

// TestAggregateTruncatesAtTheBucketLimit pins the cap: more distinct group values
// than the limit yields exactly the limit and a truncated flag, and the cap is
// reported in the log instead of being applied silently.
func TestAggregateTruncatesAtTheBucketLimit(t *testing.T) {
	h := newHarness(t)
	f := newFixture(t, h)
	const total = 1005
	seed := `INSERT INTO records (id, tenant_id, table_id, data, version, created_at, updated_at)
		SELECT 'R' || lpad(i::text, 25, '0'), $1, $2,
		       jsonb_build_object($3::text, 'v' || lpad(i::text, 5, '0')), 1, now(), now()
		FROM generate_series(1, 1005) AS i`
	if _, err := h.pool.Exec(context.Background(), seed, f.tenant, f.table, f.primary); err != nil {
		t.Fatalf("seed %d records: %v", total, err)
	}
	res := h.aggregate(f.table, f.tenant, f.owner, map[string]any{
		"group_by": []string{f.primary}, "metrics": []map[string]any{{"fn": "count"}},
	})
	if res.status != http.StatusOK {
		t.Fatalf("aggregate = %d %s", res.status, res.raw)
	}
	buckets, _ := res.body["buckets"].([]any)
	if len(buckets) != query.AggregateBucketLimit {
		t.Fatalf("buckets = %d, want %d", len(buckets), query.AggregateBucketLimit)
	}
	if truncated, _ := res.body["truncated"].(bool); !truncated {
		t.Fatalf("truncated = false, want true: %s", res.raw)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "bucket limit") {
		t.Fatalf("the truncation must be logged, logs = %s", logs)
	}
}
