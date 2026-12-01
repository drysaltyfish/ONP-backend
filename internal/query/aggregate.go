package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// AggregateBucketLimit is the maximum number of buckets one response carries.
// A wider result is truncated and flagged, never silently cut.
const AggregateBucketLimit = 1000

// maxAggregateGroups is the number of group dimensions one aggregate accepts.
const maxAggregateGroups = 2

// The metric functions of the aggregate contract.
const (
	metricCount = "count"
	metricSum   = "sum"
	metricAvg   = "avg"
	metricMin   = "min"
	metricMax   = "max"
)

// duplexLink is the relation type ticket 02 registers. It groups like the M1
// link field; naming the type keeps the whitelist independent of whether the
// registry of this branch already knows it.
const duplexLink = fieldtype.Type("duplex_link")

// AggregateRequest is one aggregate query: the same filter DSL as the record
// list, up to two group dimensions and at least one metric.
type AggregateRequest struct {
	Filter  map[string]any
	GroupBy []string
	Metrics []Metric
}

// Metric is one aggregate metric. Field is empty only for a field-less count,
// which counts the rows of the scope.
type Metric struct {
	Field string
	Fn    string
}

// Bucket is one group of the result: the group key keyed by field ID and the
// metric values keyed by metric key ("count", or "<fn>:<field_id>").
type Bucket struct {
	Key     map[string]any `json:"key"`
	Metrics map[string]any `json:"metrics"`
}

// AggregateResult is one aggregate response. Truncated reports that more
// buckets exist than AggregateBucketLimit.
type AggregateResult struct {
	Buckets   []Bucket `json:"buckets"`
	Truncated bool     `json:"truncated"`
}

// aggregateMetric is one compiled metric expression.
type aggregateMetric struct {
	// key is the response member of the metric.
	key string
	// expr is the parameterized SQL aggregate.
	expr string
	// count metrics scan as an integer, the others as an exact decimal.
	count bool
}

// aggregatePlan is one compiled aggregate: the resolved group dimensions and the
// metric expressions. The WHERE clause is compiled by the same entry the record
// list uses, so it is not part of this value.
type aggregatePlan struct {
	groups  []data.Field
	metrics []aggregateMetric
}

// Aggregate computes the buckets of one aggregate query. The read scope is the
// authorization of the record list and the row predicate is ANDed through the
// same compiler entry, so a summary can never count a row the caller may not
// read. A group key that is absent is its own bucket, and every metric skips
// null values.
func (s *Service) Aggregate(ctx context.Context, tableID string, req AggregateRequest) (AggregateResult, error) {
	scope, err := s.records.ReadScope(ctx, tableID)
	if err != nil {
		return AggregateResult{}, err
	}
	cat := s.catalog(scope)
	if err := s.resolveLookups(ctx, cat, req.Filter, scope.Desc.RowPredicate); err != nil {
		return AggregateResult{}, err
	}
	compiled, err := cat.compileAggregate(req)
	if err != nil {
		return AggregateResult{}, err
	}
	scopeWhere, err := cat.scopeClause(req.Filter, scope.Desc.RowPredicate)
	if errors.Is(err, errPredicateUnevaluable) {
		// A predicate this compiler cannot evaluate is treated as "no row is in
		// scope", exactly like the record list: the request still answers 200 with
		// an empty result.
		s.log.WarnContext(ctx, "row predicate could not be compiled; the aggregate counts no rows",
			"table_id", scope.Table.ID, "error", err)
		return AggregateResult{Buckets: []Bucket{}}, nil
	}
	if err != nil {
		return AggregateResult{}, err
	}
	args := []any{scope.Table.ID, scope.Table.TenantID}
	where := "table_id = $1 AND tenant_id = $2 AND deleted_at IS NULL"
	if scopeWhere.sql != "" {
		where += " AND " + rebase(scopeWhere.sql, len(args))
		args = append(args, scopeWhere.args...)
	}
	result, err := s.runAggregate(ctx, scope.Table.ID, compiled, where, args)
	if err != nil {
		return AggregateResult{}, err
	}
	return result, nil
}

// aggregateStatement renders the SELECT of one compiled aggregate. Every value
// is a parameter; the only literals are the quoted field IDs, which come from the
// stored field definitions exactly like the filter compiler's JSON paths. The
// clause is pure so the compilation can be asserted without a database.
func aggregateStatement(plan aggregatePlan, where string, argCount int) string {
	selects := make([]string, 0, len(plan.groups)+len(plan.metrics))
	groups := make([]string, 0, len(plan.groups))
	order := make([]string, 0, len(plan.groups))
	for _, field := range plan.groups {
		quoted := quoteField(field.ID)
		// The whole stored JSON value is the group key, so a multi-value field
		// groups by its value as stored rather than by one member of it.
		selects = append(selects, "(data->"+quoted+")")
		groups = append(groups, "(data->"+quoted+")")
		// Ordering by the group expression keeps the bucket order deterministic
		// and lets the planner reuse the same value for the sort; jsonb has a
		// total order and two distinct keys never compare equal.
		order = append(order, "(data->"+quoted+") ASC NULLS LAST")
	}
	for _, metric := range plan.metrics {
		selects = append(selects, metric.expr)
	}
	statement := "SELECT " + strings.Join(selects, ", ") + " FROM records WHERE " + where
	if len(groups) > 0 {
		statement += " GROUP BY " + strings.Join(groups, ", ") + " ORDER BY " + strings.Join(order, ", ")
	}
	return statement + fmt.Sprintf(" LIMIT $%d", argCount+1)
}

// runAggregate executes one compiled aggregate and shapes the buckets.
func (s *Service) runAggregate(ctx context.Context, tableID string, plan aggregatePlan, where string, args []any) (AggregateResult, error) {
	statement := aggregateStatement(plan, where, len(args))
	args = append(args, AggregateBucketLimit+1)

	rows, err := s.pool.Query(ctx, statement, args...)
	if _, err := db.One("aggregate", []Bucket{}, err); err != nil {
		return AggregateResult{}, err
	}
	defer rows.Close()

	keyBytes := make([][]byte, len(plan.groups))
	counts := make([]int64, len(plan.metrics))
	decimals := make([]pgtype.Text, len(plan.metrics))
	dest := make([]any, 0, len(plan.groups)+len(plan.metrics))
	for index := range plan.groups {
		dest = append(dest, &keyBytes[index])
	}
	for index, metric := range plan.metrics {
		if metric.count {
			dest = append(dest, &counts[index])
			continue
		}
		dest = append(dest, &decimals[index])
	}
	buckets, err := db.Collect(rows, func(row pgx.Rows) (Bucket, error) {
		if err := row.Scan(dest...); err != nil {
			return Bucket{}, err
		}
		return plan.bucket(keyBytes, counts, decimals)
	})
	if _, err := db.One("aggregate", buckets, err); err != nil {
		return AggregateResult{}, err
	}
	result := AggregateResult{Buckets: buckets}
	if len(buckets) > AggregateBucketLimit {
		result.Buckets = buckets[:AggregateBucketLimit]
		result.Truncated = true
		s.log.WarnContext(ctx, "aggregate reached the bucket limit; the result is truncated",
			"table_id", tableID, "limit", AggregateBucketLimit)
	}
	return result, nil
}

// bucket shapes one scanned row. A JSON null and an absent key both become a
// null group key, and a metric over no value stays null instead of a fake zero.
func (p aggregatePlan) bucket(keyBytes [][]byte, counts []int64, decimals []pgtype.Text) (Bucket, error) {
	key := make(map[string]any, len(p.groups))
	for index, field := range p.groups {
		var value any
		if len(keyBytes[index]) > 0 {
			if err := json.Unmarshal(keyBytes[index], &value); err != nil {
				return Bucket{}, fmt.Errorf("aggregate: group key %s: %w", field.ID, err)
			}
		}
		key[field.ID] = value
	}
	metrics := make(map[string]any, len(p.metrics))
	for index, metric := range p.metrics {
		if metric.count {
			metrics[metric.key] = counts[index]
			continue
		}
		if !decimals[index].Valid {
			metrics[metric.key] = nil
			continue
		}
		// The cast runs on an exact numeric, so the canonical decimal keeps every
		// digit the database computed instead of a float64 rounding.
		canonical, ok := fieldtype.CanonicalDecimal(decimals[index].String)
		if !ok {
			return Bucket{}, fmt.Errorf("aggregate: %s is not a decimal: %s", metric.key, decimals[index].String)
		}
		metrics[metric.key] = json.Number(canonical)
	}
	return Bucket{Key: key, Metrics: metrics}, nil
}

// compileAggregate validates the group dimensions and the metrics against the
// readable fields of the catalogue. A field the caller may not read is the same
// 403 the read path answers; a field that cannot participate in an aggregate is
// 422 validation.aggregate_not_supported.
func (c *catalog) compileAggregate(req AggregateRequest) (aggregatePlan, error) {
	plan := aggregatePlan{}
	if len(req.GroupBy) > maxAggregateGroups {
		return aggregatePlan{}, errAggregateShape("group_by may not carry more than 2 fields")
	}
	seenGroups := make(map[string]struct{}, len(req.GroupBy))
	for _, fieldID := range req.GroupBy {
		field, err := c.aggregateField(fieldID)
		if err != nil {
			return aggregatePlan{}, err
		}
		if !GroupableType(field.Type) {
			return aggregatePlan{}, errAggregateNotSupported(fieldID, "this field type cannot be a group dimension")
		}
		if _, duplicate := seenGroups[fieldID]; duplicate {
			return aggregatePlan{}, errAggregateShape("group_by repeats field " + fieldID)
		}
		seenGroups[fieldID] = struct{}{}
		plan.groups = append(plan.groups, field)
	}
	if len(req.Metrics) == 0 {
		return aggregatePlan{}, errAggregateShape("metrics needs at least one entry")
	}
	seenMetrics := make(map[string]struct{}, len(req.Metrics))
	for _, metric := range req.Metrics {
		compiled, err := c.compileMetric(metric)
		if err != nil {
			return aggregatePlan{}, err
		}
		if _, duplicate := seenMetrics[compiled.key]; duplicate {
			return aggregatePlan{}, errAggregateShape("duplicate metric: " + compiled.key)
		}
		seenMetrics[compiled.key] = struct{}{}
		plan.metrics = append(plan.metrics, compiled)
	}
	return plan, nil
}

// compileMetric resolves one metric. A field-less metric is only a row count;
// the numeric functions need a number field.
func (c *catalog) compileMetric(metric Metric) (aggregateMetric, error) {
	fn := strings.ToLower(strings.TrimSpace(metric.Fn))
	switch fn {
	case metricCount, metricSum, metricAvg, metricMin, metricMax:
	default:
		return aggregateMetric{}, errAggregateNotSupported(metric.Field, "the metric function is not supported: "+metric.Fn)
	}
	if metric.Field == "" {
		if fn != metricCount {
			return aggregateMetric{}, errAggregateShape("the " + fn + " metric needs a field")
		}
		return aggregateMetric{key: fn, expr: "count(*)", count: true}, nil
	}
	field, err := c.aggregateField(metric.Field)
	if err != nil {
		return aggregateMetric{}, err
	}
	if computedField(field.Type) {
		return aggregateMetric{}, errAggregateNotSupported(field.ID, "a computed field cannot be a metric")
	}
	quoted := quoteField(field.ID)
	if fn == metricCount {
		// The text form of a JSON null is SQL NULL, so a count over a field
		// counts the values and skips the nulls, like every other metric.
		return aggregateMetric{key: fn + ":" + field.ID, expr: "count(data->>" + quoted + ")", count: true}, nil
	}
	if field.Type != fieldtype.Number {
		return aggregateMetric{}, errAggregateNotSupported(field.ID, "the "+fn+" metric needs a number field")
	}
	// The aggregate is computed as an exact numeric and read back as text: the
	// response keeps every digit the database produced instead of a float64
	// rounding.
	return aggregateMetric{
		key:  fn + ":" + field.ID,
		expr: "(" + fn + "((data->>" + quoted + ")::numeric))::text",
	}, nil
}

// aggregateField resolves one field reference of an aggregate request. An id
// that is not an active field is a validation failure; a field the caller may
// not read is the same 403 the read path answers.
func (c *catalog) aggregateField(fieldID string) (data.Field, error) {
	if !validFieldID(fieldID) {
		return data.Field{}, errAggregateShape("field must be a field id: " + fieldID)
	}
	field, known := c.byID[fieldID]
	if !known {
		return data.Field{}, errAggregateShape("unknown field: " + fieldID)
	}
	if !c.isReadable(fieldID) {
		return data.Field{}, policy.FieldForbidden([]string{fieldID})
	}
	return field, nil
}

// computedField reports whether a type is derived at read time instead of being
// stored in the row: ticket 09's lookup and the formula engine have no cell value
// to group or measure, so no aggregate may reference them.
func computedField(t fieldtype.Type) bool {
	switch t {
	case fieldtype.Lookup, fieldtype.Type("formula"):
		return true
	default:
		return false
	}
}

// GroupableType reports whether a field type may be a group dimension. The
// multi-value types are grouped by their whole stored value.
//
// This is the one source of the whitelist (F-VEW-003): the aggregate, the
// grouped read order and the view configuration validator all ask this
// function, so a view can never store a dimension the read path refuses. It is
// exported because package views validates a stored configuration before the
// read path ever sees it.
func GroupableType(t fieldtype.Type) bool {
	switch t {
	case fieldtype.Text, fieldtype.SingleSelect, fieldtype.MultiSelect, fieldtype.Date,
		fieldtype.Checkbox, fieldtype.User, fieldtype.Link, duplexLink:
		return true
	default:
		return false
	}
}

func errAggregateShape(reason string) *errs.Error {
	e := errs.Invalid(reason)
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError("aggregate", reason)}}
	return e
}

func errAggregateNotSupported(fieldID, reason string) *errs.Error {
	e := errs.New("validation.aggregate_not_supported", http.StatusUnprocessableEntity, reason)
	details := map[string]any{"reason": reason}
	if fieldID != "" {
		details["field"] = fieldID
	}
	e.Details = details
	return e
}
