package query

import (
	"net/http"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/records"
)

// Routes describes the record read endpoints. Every path is relative to the
// version prefix, so several slices share the /tables prefix on the same
// router; the method distinguishes the read routes from the write routes of
// ticket 07.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/tables/{table_id}/records", httpx.Endpoint(s.handleList)),
		httpx.Post("/tables/{table_id}/records:query", httpx.Endpoint(s.handleQuery)),
		httpx.Get("/tables/{table_id}/records/{record_id}", httpx.Endpoint(s.handleGetRecord)),
	}
}

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	tenantID := reqctx.TenantID(r.Context())
	limit, offset, cursor, err := s.pageInput(r, tenantID)
	if err != nil {
		return httpx.Result{}, err
	}
	page, err := s.Page(r.Context(), httpx.PathParam(r, "table_id"), Request{Limit: limit, Offset: offset, Cursor: cursor})
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: recordPage(page)}, nil
}

func (s *Service) handleQuery(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var body queryBody
	if err := httpx.Decode(w, r, &body); err != nil {
		return httpx.Result{}, err
	}
	tenantID := reqctx.TenantID(r.Context())
	limit, offset, cursor, err := s.pageInput(r, tenantID)
	if err != nil {
		return httpx.Result{}, err
	}
	if err := body.checkDuplicates(r); err != nil {
		return httpx.Result{}, err
	}
	req := Request{
		Filter: body.Filter,
		Sort:   body.Sort,
		Limit:  limit,
		Offset: offset,
		Cursor: cursor,
		Fields: body.Fields,
	}
	if body.Limit != nil {
		req.Limit = *body.Limit
	}
	if body.Offset != nil {
		req.Offset = body.Offset
	}
	if body.Cursor != nil {
		req.Cursor = *body.Cursor
	}
	page, err := s.Page(r.Context(), httpx.PathParam(r, "table_id"), req)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: recordPage(page)}, nil
}

func (s *Service) handleGetRecord(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	record, err := s.GetRecord(r.Context(), httpx.PathParam(r, "table_id"), httpx.PathParam(r, "record_id"), fieldsParam(r))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: record}, nil
}

// pageInput resolves the paging form of a records request. The read supports
// both forms, so the request picks one; asking for both at once stays the
// validation failure clients already know.
func (s *Service) pageInput(r *http.Request, tenantID string) (limit int, offset *int, cursor string, err error) {
	q := r.URL.Query()
	if q.Has("offset") && q.Has("cursor") {
		return 0, nil, "", errs.Invalid("offset and cursor are mutually exclusive")
	}
	if q.Has("cursor") {
		keyset, err := pagination.Keyset(r, s.limitProvider(), tenantID)
		if err != nil {
			return 0, nil, "", err
		}
		return keyset.Limit, nil, keyset.Cursor, nil
	}
	offsetPage, err := pagination.Offset(r, s.limitProvider(), tenantID)
	if err != nil {
		return 0, nil, "", err
	}
	if q.Get("offset") == "" {
		return offsetPage.Limit, nil, "", nil
	}
	return offsetPage.Limit, &offsetPage.Offset, "", nil
}

// recordPage renders one read in the shared page envelope. This resource
// serves both pagination forms, so the fields the service filled decide the
// shape: total while paging by offset, next_cursor while another page exists.
// The offset page that hands over to a cursor walk carries both, which is the
// shape clients already rely on, so neither member is dropped here.
func recordPage(page Page) pagination.Page[records.Record] {
	return pagination.Page[records.Record]{
		Items:      page.Items,
		Total:      page.Total,
		NextCursor: page.NextCursor,
	}
}

// queryBody is the request body of records:query. Presence flags are pointers so
// the handler can tell an omitted member from an explicit value and refuse a
// parameter that also appears in the query string.
type queryBody struct {
	Filter map[string]any `json:"filter"`
	Sort   []SortKey      `json:"sort"`
	Limit  *int           `json:"limit"`
	Offset *int           `json:"offset"`
	Cursor *string        `json:"cursor"`
	Fields []string       `json:"fields"`
}

// checkDuplicates refuses a pagination parameter present in both the query
// string and the body: two sources for one page would be ambiguous.
func (b queryBody) checkDuplicates(r *http.Request) error {
	query := r.URL.Query()
	duplicates := make([]string, 0, 4)
	if b.Limit != nil && query.Has("limit") {
		duplicates = append(duplicates, "limit")
	}
	if b.Offset != nil && query.Has("offset") {
		duplicates = append(duplicates, "offset")
	}
	if b.Cursor != nil && query.Has("cursor") {
		duplicates = append(duplicates, "cursor")
	}
	if b.Fields != nil && query.Has("fields") {
		duplicates = append(duplicates, "fields")
	}
	if len(duplicates) > 0 {
		fields := make([]map[string]any, 0, len(duplicates))
		for _, name := range duplicates {
			fields = append(fields, errs.FieldError(name, "appears in both the query string and the body"))
		}
		return errs.Fields("a parameter must not appear in both the query string and the body", fields)
	}
	return nil
}

// fieldsParam reads the explicit field selection of the single-record read. Both
// ?fields=a&fields=b and ?fields=a,b are accepted.
func fieldsParam(r *http.Request) []string {
	values, present := r.URL.Query()["fields"]
	if !present {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				out = append(out, part)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// limitProvider adapts the injected page-size provider to the pagination
// entry points.
func (s *Service) limitProvider() pagination.LimitProvider {
	if s.config == nil {
		return nil
	}
	return s.config
}
