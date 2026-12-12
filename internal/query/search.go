package query

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/jackc/pgx/v5"
)

// The search protocol bounds: a search is a top-N lookup, not a paged list, so
// it has no cursor and no total and it refuses a page wider than the contract.
const (
	searchDefaultLimit = 20
	searchMaxLimit     = 100
)

// Searcher is the token space and index gate of the full-table search (ticket
// 17). search.Service implements it. The query path keeps the statement, the
// projection and the row predicate; the searcher owns only what makes the
// tokens comparable with the index.
type Searcher interface {
	// Gate refuses a search while the tenant index is not current and returns
	// the documented 409 instead of a partial answer.
	Gate(ctx context.Context, tenantID string) error
	// QueryTokens segments a query into its search terms.
	QueryTokens(query string) []string
	// Fragments locates the terms in one stored text value for the highlight.
	Fragments(text string, terms []string) []string
}

// SearchQuery is one full-table search request.
type SearchQuery struct {
	// Q is the user query.
	Q string
	// Fields is the explicit field selection: the same reach as the list
	// "fields" parameter. It bounds both the searched fields and the returned
	// cells; nil means every readable field, searched over the readable text
	// fields.
	Fields []string
	// Limit is the page size; zero means searchDefaultLimit.
	Limit int
}

// SearchResult is one search response. Highlights maps a record ID to the
// fragments of each matched field; Truncated reports that more records match
// than the page carried.
type SearchResult struct {
	Items      []records.Record               `json:"items"`
	Highlights map[string]map[string][]string `json:"highlights"`
	Truncated  bool                           `json:"truncated"`
}

// Search runs one full-table search inside the caller's read scope. The row
// predicate is ANDed through the same compiler entry the record list and the
// aggregate use, the matched fields are the readable text fields (or the
// explicit selection), and the response goes through the same projection and
// field trimming as a list page, so a search can never return a row or a cell
// the caller may not read (spec D7.2/D8.1).
func (s *Service) Search(ctx context.Context, tableID string, in SearchQuery) (SearchResult, error) {
	scope, err := s.records.ReadScope(ctx, tableID)
	if err != nil {
		return SearchResult{}, err
	}
	query := strings.TrimSpace(in.Q)
	if query == "" {
		return SearchResult{}, errSearchQueryEmpty()
	}
	limit := in.Limit
	if limit == 0 {
		limit = searchDefaultLimit
	}
	if limit < 0 {
		return SearchResult{}, errs.Fields("limit must be a positive integer",
			[]map[string]any{errs.FieldError("limit", "must be a positive integer")})
	}
	if limit > searchMaxLimit {
		return SearchResult{}, pagination.PageSizeExceeded(limit, searchMaxLimit)
	}
	cat := s.catalog(scope)
	selection, err := s.selection(cat, in.Fields)
	if err != nil {
		return SearchResult{}, err
	}
	targets := searchTargets(cat, selection)
	empty := SearchResult{Items: []records.Record{}, Highlights: map[string]map[string][]string{}}
	terms := s.searcher.QueryTokens(query)
	if len(terms) == 0 || len(targets) == 0 {
		// A query that filtered down to nothing (only function words) is an
		// empty answer, not an empty tsquery: an empty tsquery would match every
		// row (spec D7.2).
		return empty, nil
	}
	// The index gate runs last: an empty query or an unreadable field is the
	// caller's answer even while the tenant index is being rebuilt, and a request
	// that never touches the index should not be refused with 409.
	if err := s.searcher.Gate(ctx, scope.Table.TenantID); err != nil {
		return SearchResult{}, err
	}
	scopeClause, err := cat.scopeClause(nil, scope.Desc.RowPredicate)
	if errors.Is(err, errPredicateUnevaluable) {
		s.log.WarnContext(ctx, "row predicate could not be compiled; a search returns no rows",
			"table_id", scope.Table.ID, "error", err)
		return empty, nil
	}
	if err != nil {
		return SearchResult{}, err
	}
	items, truncated, err := s.runSearch(ctx, scope, cat, scopeClause, selection, targets, terms, limit)
	if err != nil {
		return SearchResult{}, err
	}
	if err := s.decorate(ctx, scope.Table, scope.Fields, items); err != nil {
		return SearchResult{}, err
	}
	result := SearchResult{Items: items, Highlights: s.highlightsOf(cat, items, terms), Truncated: truncated}
	if result.Highlights == nil {
		result.Highlights = map[string]map[string][]string{}
	}
	return result, nil
}

// searchTargets lists the field IDs a query matches against: the readable
// text-like fields, narrowed to the explicit selection when the request has one.
// A field the caller may not read never becomes a match target, so a hit cannot
// leak the existence of an unreadable value.
func searchTargets(cat *catalog, selection map[string]struct{}) []string {
	out := make([]string, 0, len(cat.list))
	for _, field := range cat.list {
		if !searchable(field) || !cat.isReadable(field.ID) {
			continue
		}
		if selection != nil {
			if _, selected := selection[field.ID]; !selected {
				continue
			}
		}
		out = append(out, field.ID)
	}
	return out
}

// searchable reports whether a field type is part of the search index. It is the
// same rule the index writer applies; the two must agree or a query would target
// a field that has no rows.
func searchable(field data.Field) bool {
	switch field.Type {
	case fieldtype.Text, fieldtype.Phone, fieldtype.URL:
		return true
	default:
		return false
	}
}

// runSearch executes the match and projects the page. The match itself is an
// inner join on the record IDs the index returned, so the GIN index drives the
// statement and the record scan only sees the hits.
func (s *Service) runSearch(ctx context.Context, scope records.ReadScope, cat *catalog,
	scopeClause clause, selection map[string]struct{}, targets, terms []string, limit int) ([]records.Record, bool, error) {
	args := []any{scope.Table.ID, scope.Table.TenantID, targets, strings.Join(terms, " ")}
	where := "records.table_id = $1 AND records.tenant_id = $2 AND records.deleted_at IS NULL"
	if scopeClause.sql != "" {
		where += " AND " + rebase(scopeClause.sql, len(args))
		args = append(args, scopeClause.args...)
	}
	// The expression of the index (to_tsvector with the literal simple
	// configuration) is repeated verbatim, which is what lets the planner use the
	// GIN index; plainto_tsquery ANDs the terms, so a record must carry every one.
	statement := "SELECT " + records.RecordColumns + " FROM records" +
		" JOIN (SELECT DISTINCT record_id FROM record_search WHERE table_id = $1" +
		" AND field_id = ANY($3) AND to_tsvector('simple', tokens) @@ plainto_tsquery('simple', $4)) hit" +
		" ON hit.record_id = records.id WHERE " + where + " ORDER BY records.id"
	statement += fmt.Sprintf(" LIMIT $%d", len(args)+1)
	args = append(args, limit+1)

	rows, err := s.pool.Query(ctx, statement, args...)
	if _, err := db.One("record", []records.Record{}, err); err != nil {
		return nil, false, err
	}
	defer rows.Close()
	capability := records.NewWritability(s.registry, scope.Fields, scope.Desc)
	fetched, err := db.Collect(rows, func(row pgx.Rows) (records.Record, error) {
		record, err := records.ScanRecord(row)
		if err != nil {
			return records.Record{}, err
		}
		record.CanWrite, record.FieldsWritable = capability.Of(record.Data)
		return project(cat, record, selection, nil), nil
	})
	if _, err := db.One("record", fetched, err); err != nil {
		return nil, false, err
	}
	truncated := len(fetched) > limit
	if truncated {
		fetched = fetched[:limit]
	}
	if fetched == nil {
		fetched = []records.Record{}
	}
	return fetched, truncated, nil
}

// highlightsOf builds the highlight map of the returned records. Only the cells
// the response actually carries are searched for the terms, so the highlight
// cannot reveal a field the projection withheld.
func (s *Service) highlightsOf(cat *catalog, items []records.Record, terms []string) map[string]map[string][]string {
	out := make(map[string]map[string][]string, len(items))
	for _, record := range items {
		fields := make(map[string][]string, 2)
		ids := make([]string, 0, len(record.Data))
		for fieldID := range record.Data {
			ids = append(ids, fieldID)
		}
		sort.Strings(ids)
		for _, fieldID := range ids {
			field, known := cat.byID[fieldID]
			if !known || !searchable(field) {
				continue
			}
			text, ok := record.Data[fieldID].(string)
			if !ok || text == "" {
				continue
			}
			if fragments := s.searcher.Fragments(text, terms); len(fragments) > 0 {
				fields[fieldID] = fragments
			}
		}
		if len(fields) > 0 {
			out[record.ID] = fields
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// errSearchQueryEmpty is the 422 of a search without a query.
func errSearchQueryEmpty() *errs.Error {
	e := errs.New("validation.search_query_empty", http.StatusUnprocessableEntity, "q must contain a search term")
	e.Details = map[string]any{"fields": []map[string]any{
		errs.FieldError("q", "q is required"),
	}}
	return e
}

// handleSearch serves GET /tables/{table_id}/records:search. The resource has no
// pagination: q, fields and limit are the whole input.
func (s *Service) handleSearch(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	values := r.URL.Query()
	limit := 0
	if raw := strings.TrimSpace(values.Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			return httpx.Result{}, errs.Fields("limit must be an integer",
				[]map[string]any{errs.FieldError("limit", "must be an integer")})
		}
		limit = parsed
	}
	result, err := s.Search(r.Context(), httpx.PathParam(r, "table_id"), SearchQuery{
		Q: values.Get("q"), Fields: fieldsParam(r), Limit: limit,
	})
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: result}, nil
}
