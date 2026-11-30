package query

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/go-chi/chi/v5"
)

// Mount registers the record read endpoints under /v1. Every route is a
// flattened path so the root composition can mount several slices on the same
// prefixes; the method distinguishes the read routes from the write routes of
// ticket 07.
func (s *Service) Mount(r chi.Router) {
	r.Get("/tables/{table_id}/records", s.handleList)
	r.Post("/tables/{table_id}/records:query", s.handleQuery)
	r.Get("/tables/{table_id}/records/{record_id}", s.handleGetRecord)
}

func (s *Service) fail(w http.ResponseWriter, r *http.Request, err error) {
	errs.LogWrite(r.Context(), s.log, w, r, err)
}

// pageResponse is the list and query envelope. total is present in offset mode
// only; next_cursor is present while another page exists.
type pageResponse struct {
	Items      []records.Record `json:"items"`
	Total      *int             `json:"total,omitempty"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) {
	tenantID := reqctx.TenantID(r.Context())
	params, err := pagination.Parse(r, s.limitProvider(), tenantID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	page, err := s.Page(r.Context(), tableIDOf(r), Request{Limit: params.Limit, Offset: params.Offset, Cursor: params.Cursor})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, pageResponse{Items: page.Items, Total: page.Total, NextCursor: page.NextCursor})
}

func (s *Service) handleQuery(w http.ResponseWriter, r *http.Request) {
	var body queryBody
	if err := decodeQuery(w, r, &body); err != nil {
		s.fail(w, r, err)
		return
	}
	tenantID := reqctx.TenantID(r.Context())
	params, err := pagination.Parse(r, s.limitProvider(), tenantID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := body.checkDuplicates(r); err != nil {
		s.fail(w, r, err)
		return
	}
	req := Request{
		Filter: body.Filter,
		Sort:   body.Sort,
		Limit:  params.Limit,
		Offset: params.Offset,
		Cursor: params.Cursor,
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
	page, err := s.Page(r.Context(), tableIDOf(r), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, pageResponse{Items: page.Items, Total: page.Total, NextCursor: page.NextCursor})
}

func (s *Service) handleGetRecord(w http.ResponseWriter, r *http.Request) {
	record, err := s.GetRecord(r.Context(), tableIDOf(r), chi.URLParam(r, "record_id"), fieldsParam(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, record)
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

// decodeQuery decodes the query body keeping numbers as json.Number: a decimal
// filter value must not be rounded through float64 before it reaches the
// compiler.
func decodeQuery(w http.ResponseWriter, r *http.Request, dst *queryBody) error {
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if err := decoder.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return errs.Invalid("request body is required")
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errs.New("request.too_large", http.StatusRequestEntityTooLarge, "request body too large")
		}
		return errs.Invalid("invalid JSON body")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return errs.Invalid("request body must contain a single JSON value")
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

func tableIDOf(r *http.Request) string { return chi.URLParam(r, "table_id") }

// limitProvider adapts the injected page-size provider to pagination.Parse.
func (s *Service) limitProvider() pagination.LimitProvider {
	if s.config == nil {
		return nil
	}
	return s.config
}
