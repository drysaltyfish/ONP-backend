package views

import (
	"context"
	"fmt"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/query"
)

// This file owns the grouped half of a view read (spec D2.3). A grouped read is
// still one flat page of records — the client renders the sections — but the
// rows are ordered by the group dimensions and the response carries the group
// summary.
//
// The summary is not computed here: it is one aggregate request compiled by the
// same pipeline that compiles the page. The row predicate, the field
// readability and the bucket cap are therefore identical on both sides, which
// is what keeps "the number next to a group" equal to "the rows of that group".

// groupFieldIDs is the group dimension list the query pipeline orders by, in
// configuration order.
func groupFieldIDs(group []data.Field) []string {
	ids := make([]string, 0, len(group))
	for _, field := range group {
		ids = append(ids, field.ID)
	}
	return ids
}

// groupSummary computes the group counts of one grouped read. The filter is the
// view's effective filter, so the summary counts exactly the rows the page can
// return; a group dimension the caller may not read is the same 403 the read
// path answers.
func (s *Service) groupSummary(ctx context.Context, tableID string, filter map[string]any, group []data.Field) ([]Group, bool, error) {
	ids := groupFieldIDs(group)
	result, err := s.records.Aggregate(ctx, tableID, query.AggregateRequest{
		Filter:  filter,
		GroupBy: ids,
		Metrics: []query.Metric{{Fn: "count"}},
	})
	if err != nil {
		return nil, false, err
	}
	groups := make([]Group, 0, len(result.Buckets))
	for _, bucket := range result.Buckets {
		count, ok := bucketCount(bucket.Metrics)
		if !ok {
			// The request asked for exactly one metric, so a bucket without it is a
			// broken compiler contract, never a group of zero rows.
			return nil, false, fmt.Errorf("views: group bucket without the count metric: %v", bucket.Metrics)
		}
		entry := Group{FieldID: ids[0], Value: bucket.Key[ids[0]], Count: count}
		if len(ids) > 1 {
			// One outer pair does not identify a leaf of a two-dimensional
			// grouping, so the whole key travels with the entry.
			entry.Key = bucket.Key
		}
		groups = append(groups, entry)
	}
	return groups, result.Truncated, nil
}

// bucketCount reads the row count out of one aggregate bucket.
func bucketCount(metrics map[string]any) (int64, bool) {
	switch value := metrics["count"].(type) {
	case int64:
		return value, true
	case int:
		return int64(value), true
	default:
		return 0, false
	}
}
