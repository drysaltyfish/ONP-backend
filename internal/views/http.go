package views

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Routes describes the view endpoints. Every path is relative to the version
// prefix, so several slices share the /tables prefix on the same router. The
// form endpoints of the OpenAPI document are still absent (ticket 11 answers
// 404 for them); the sharing surface of ticket 10 is mounted here.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/tables/{table_id}/views", httpx.Endpoint(s.handleList)),
		httpx.Post("/tables/{table_id}/views", httpx.Endpoint(s.handleCreate)),
		httpx.Get("/views/{view_id}", httpx.Endpoint(s.handleGet)),
		httpx.Patch("/views/{view_id}", httpx.Endpoint(s.handleUpdate)),
		httpx.Delete("/views/{view_id}", httpx.Endpoint(s.handleDelete)),
		httpx.Post("/views/{view_id}/duplicate", httpx.Endpoint(s.handleDuplicate)),
		httpx.Get("/views/{view_id}/records", httpx.Endpoint(s.handleRecords)),
		httpx.Get("/views/{view_id}/form", httpx.Endpoint(s.handleGetFormConfig)),
		httpx.Patch("/views/{view_id}/form", httpx.Endpoint(s.handleUpdateFormConfig)),
		httpx.Get("/views/{view_id}/sharing", httpx.Endpoint(s.handleGetSharing)),
		httpx.Patch("/views/{view_id}/sharing", httpx.Endpoint(s.handleUpdateSharing)),
		httpx.Post("/views/{view_id}/sharing/tokens", httpx.Endpoint(s.handleCreateShareToken)),
		httpx.Delete("/views/{view_id}/sharing/tokens/{token_id}", httpx.Endpoint(s.handleRevokeShareToken)),
		httpx.Get("/shared/views/{token}/records", httpx.Endpoint(s.handleSharedRecords)),
	}
}

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	views, err := s.List(r.Context(), httpx.PathParam(r, "table_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewItemsPage(views)}, nil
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
	both, err := pagination.ForBoth(r, configsvc.PageLimitProvider(s.config), reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	page, err := s.Records(r.Context(), httpx.PathParam(r, "view_id"), both.Form())
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: page}, nil
}
