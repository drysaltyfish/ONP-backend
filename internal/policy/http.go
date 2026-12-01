package policy

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Routes describes the role and role-binding endpoints. The root composition
// mounts the table next to the other slices.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/apps/{app_id}/roles", httpx.Endpoint(s.handleListRoles)),
		httpx.Post("/apps/{app_id}/roles", httpx.Endpoint(s.handleCreateRole)),
		httpx.Get("/apps/{app_id}/roles/{role_id}", httpx.Endpoint(s.handleGetRole)),
		httpx.Patch("/apps/{app_id}/roles/{role_id}", httpx.Endpoint(s.handleUpdateRole)),
		httpx.Delete("/apps/{app_id}/roles/{role_id}", httpx.Endpoint(s.handleDeleteRole)),
		httpx.Get("/apps/{app_id}/role-bindings", httpx.Endpoint(s.handleListBindings)),
		httpx.Post("/apps/{app_id}/role-bindings", httpx.Endpoint(s.handleCreateBinding)),
		httpx.Delete("/apps/{app_id}/role-bindings/{binding_id}", httpx.Endpoint(s.handleDeleteBinding)),
	}
}

// --- roles ---

func (s *Service) handleListRoles(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	p, err := pagination.Offset(r, nil, reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	roles, err := s.ListRoles(r.Context(), httpx.PathParam(r, "app_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	pages, total := pageRoles(roles, p)
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewOffsetPage(pages, total)}, nil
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
	p, err := pagination.Offset(r, nil, reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	bindings, err := s.ListBindings(r.Context(), httpx.PathParam(r, "app_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	pages, total := pageBindings(bindings, p)
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewOffsetPage(pages, total)}, nil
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
func pageRoles(roles []Role, p pagination.OffsetRequest) ([]Role, int) {
	total := len(roles)
	start, end := pageBounds(total, p)
	return roles[start:end], total
}

func pageBindings(bindings []RoleBinding, p pagination.OffsetRequest) ([]RoleBinding, int) {
	total := len(bindings)
	start, end := pageBounds(total, p)
	return bindings[start:end], total
}

// pageBounds clamps the requested window to the list: an offset past the end
// is an empty page, not an error.
func pageBounds(total int, p pagination.OffsetRequest) (int, int) {
	offset := min(p.Offset, total)
	return offset, min(offset+p.Limit, total)
}
