package policy

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
)

// Mount registers the role and role-binding endpoints under /v1. The root
// composition mounts this next to the other slices.
func (s *Service) Mount(r chi.Router) {
	r.Get("/apps/{app_id}/roles", httpx.Endpoint(s.handleListRoles))
	r.Post("/apps/{app_id}/roles", httpx.Endpoint(s.handleCreateRole))
	r.Get("/apps/{app_id}/roles/{role_id}", httpx.Endpoint(s.handleGetRole))
	r.Patch("/apps/{app_id}/roles/{role_id}", httpx.Endpoint(s.handleUpdateRole))
	r.Delete("/apps/{app_id}/roles/{role_id}", httpx.Endpoint(s.handleDeleteRole))
	r.Get("/apps/{app_id}/role-bindings", httpx.Endpoint(s.handleListBindings))
	r.Post("/apps/{app_id}/role-bindings", httpx.Endpoint(s.handleCreateBinding))
	r.Delete("/apps/{app_id}/role-bindings/{binding_id}", httpx.Endpoint(s.handleDeleteBinding))
}

type listResponse[T any] struct {
	Items []T `json:"items"`
	Total int `json:"total"`
}

// --- roles ---

func (s *Service) handleListRoles(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	p, err := pagination.Parse(r, nil, reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	roles, err := s.ListRoles(r.Context(), httpx.PathParam(r, "app_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	pages, total := pageRoles(roles, p)
	return httpx.Result{Status: http.StatusOK, Body: listResponse[Role]{Items: pages, Total: total}}, nil
}

func (s *Service) handleCreateRole(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var req RoleInput
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	role, err := s.CreateRole(r.Context(), httpx.PathParam(r, "app_id"), req)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: role}, nil
}

func (s *Service) handleGetRole(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	role, err := s.GetRole(r.Context(), httpx.PathParam(r, "app_id"), httpx.PathParam(r, "role_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: role}, nil
}

func (s *Service) handleUpdateRole(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var req RolePatch
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	role, err := s.UpdateRole(r.Context(), httpx.PathParam(r, "app_id"), httpx.PathParam(r, "role_id"), req)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: role}, nil
}

func (s *Service) handleDeleteRole(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if err := s.DeleteRole(r.Context(), httpx.PathParam(r, "app_id"), httpx.PathParam(r, "role_id")); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

// --- bindings ---

func (s *Service) handleListBindings(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	p, err := pagination.Parse(r, nil, reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	bindings, err := s.ListBindings(r.Context(), httpx.PathParam(r, "app_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	pages, total := pageBindings(bindings, p)
	return httpx.Result{Status: http.StatusOK, Body: listResponse[RoleBinding]{Items: pages, Total: total}}, nil
}

func (s *Service) handleCreateBinding(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var req RoleBinding
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	binding, err := s.CreateBinding(r.Context(), httpx.PathParam(r, "app_id"), req)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: binding}, nil
}

func (s *Service) handleDeleteBinding(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if err := s.DeleteBinding(r.Context(), httpx.PathParam(r, "app_id"), httpx.PathParam(r, "binding_id")); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

// pageRoles applies the shared offset pagination to an in-memory list; roles
// per app are small and the store already returns them ordered.
func pageRoles(roles []Role, p pagination.Params) ([]Role, int) {
	total := len(roles)
	start, end := pageBounds(total, p)
	return roles[start:end], total
}

func pageBindings(bindings []RoleBinding, p pagination.Params) ([]RoleBinding, int) {
	total := len(bindings)
	start, end := pageBounds(total, p)
	return bindings[start:end], total
}

func pageBounds(total int, p pagination.Params) (int, int) {
	offset := 0
	if p.Offset != nil {
		offset = *p.Offset
	}
	if offset > total {
		offset = total
	}
	end := offset + p.Limit
	if end > total {
		end = total
	}
	return offset, end
}
