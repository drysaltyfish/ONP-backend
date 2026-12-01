package comments

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

// Routes describes the comment endpoints. Every path is relative to the
// version prefix; the record id alone is enough because the table and the
// application are resolved from the record.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/records/{record_id}/comments", httpx.Endpoint(s.handleList)),
		httpx.Post("/records/{record_id}/comments", httpx.Endpoint(s.handleCreate)),
		httpx.Patch("/comments/{comment_id}", httpx.Endpoint(s.handleUpdate)),
		httpx.Delete("/comments/{comment_id}", httpx.Endpoint(s.handleDelete)),
	}
}

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	params, err := pagination.Offset(r, nil, "")
	if err != nil {
		return httpx.Result{}, err
	}
	items, total, err := s.List(r.Context(), httpx.PathParam(r, "record_id"),
		PageParams{Limit: params.Limit, Offset: params.Offset})
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewOffsetPage(items, total)}, nil
}

func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if err := s.Delete(r.Context(), httpx.PathParam(r, "comment_id")); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleUpdate(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var patch Patch
	if err := httpx.Decode(w, r, &patch); err != nil {
		return httpx.Result{}, err
	}
	comment, err := s.Update(r.Context(), httpx.PathParam(r, "comment_id"), patch)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: comment}, nil
}

func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in CreateInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	comment, err := s.Create(r.Context(), httpx.PathParam(r, "record_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: comment}, nil
}
