package views

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/go-chi/chi/v5"
)

// Mount registers the view endpoints under /v1. Every route is a flattened
// path so the root composition can mount several slices on the same prefixes.
// The form and sharing endpoints of the OpenAPI document are deliberately not
// mounted: M1 answers 404 for them.
func (s *Service) Mount(r chi.Router) {
	r.Get("/tables/{table_id}/views", httpx.Endpoint(s.handleList))
	r.Post("/tables/{table_id}/views", httpx.Endpoint(s.handleCreate))
	r.Get("/views/{view_id}", httpx.Endpoint(s.handleGet))
	r.Patch("/views/{view_id}", httpx.Endpoint(s.handleUpdate))
	r.Delete("/views/{view_id}", httpx.Endpoint(s.handleDelete))
	r.Post("/views/{view_id}/duplicate", httpx.Endpoint(s.handleDuplicate))
	r.Get("/views/{view_id}/records", httpx.Endpoint(s.handleRecords))
}

type viewListResponse struct {
	Items []View `json:"items"`
}

// viewRecordsResponse is the view read envelope: the shared page plus the
// warnings of a stored configuration member that was ignored. The page members
// are promoted, so the JSON stays flat: items, total while paging by offset,
// next_cursor while another page exists, warnings when there is one.
type viewRecordsResponse struct {
	pagination.Page[records.Record]
	Warnings []Warning `json:"warnings,omitempty"`
}

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	views, err := s.List(r.Context(), httpx.PathParam(r, "table_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: viewListResponse{Items: views}}, nil
}

func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in Input
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	view, err := s.Create(r.Context(), httpx.PathParam(r, "table_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: view}, nil
}

func (s *Service) handleGet(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	view, err := s.Get(r.Context(), httpx.PathParam(r, "view_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: view}, nil
}

func (s *Service) handleUpdate(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var patch Patch
	if err := httpx.Decode(w, r, &patch); err != nil {
		return httpx.Result{}, err
	}
	view, err := s.Update(r.Context(), httpx.PathParam(r, "view_id"), patch)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: view}, nil
}

func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if err := s.Delete(r.Context(), httpx.PathParam(r, "view_id")); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleDuplicate(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	view, err := s.Duplicate(r.Context(), httpx.PathParam(r, "view_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: view}, nil
}

func (s *Service) handleRecords(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	tenantID := reqctx.TenantID(r.Context())
	limit, offset, cursor, err := s.pageInput(r, tenantID)
	if err != nil {
		return httpx.Result{}, err
	}
	page, err := s.Records(r.Context(), httpx.PathParam(r, "view_id"), PageParams{
		Limit: limit, Offset: offset, Cursor: cursor,
	})
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: viewRecordsResponse{
		Page: pagination.Page[records.Record]{
			Items: page.Items, Total: page.Total, NextCursor: page.NextCursor,
		},
		Warnings: page.Warnings,
	}}, nil
}

// pageInput resolves the paging form of a view read. A view read follows the
// records pipeline, so it serves both forms; asking for both at once stays the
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

// limitProvider adapts the configured page cap to the pagination entry points.
func (s *Service) limitProvider() pagination.LimitProvider {
	if s.config == nil {
		return nil
	}
	return s.config.Limits()
}
