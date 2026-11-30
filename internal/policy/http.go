package policy

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
)

// Mount registers the role and role-binding endpoints under /v1. The root
// composition mounts this next to the other slices.
func (s *Service) Mount(r chi.Router) {
	r.Get("/apps/{app_id}/roles", s.handleListRoles)
	r.Post("/apps/{app_id}/roles", s.handleCreateRole)
	r.Get("/apps/{app_id}/roles/{role_id}", s.handleGetRole)
	r.Patch("/apps/{app_id}/roles/{role_id}", s.handleUpdateRole)
	r.Delete("/apps/{app_id}/roles/{role_id}", s.handleDeleteRole)
	r.Get("/apps/{app_id}/role-bindings", s.handleListBindings)
	r.Post("/apps/{app_id}/role-bindings", s.handleCreateBinding)
	r.Delete("/apps/{app_id}/role-bindings/{binding_id}", s.handleDeleteBinding)
}

type listResponse[T any] struct {
	Items []T `json:"items"`
	Total int `json:"total"`
}

func (s *Service) fail(w http.ResponseWriter, r *http.Request, err error) {
	errs.LogWrite(r.Context(), s.log, w, r, err)
}

func appIDOf(r *http.Request) string { return chi.URLParam(r, "app_id") }

// --- roles ---

func (s *Service) handleListRoles(w http.ResponseWriter, r *http.Request) {
	p, err := pagination.Parse(r, nil, reqctx.TenantID(r.Context()))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	roles, err := s.ListRoles(r.Context(), appIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	pages, total := pageRoles(roles, p)
	httpx.JSON(w, http.StatusOK, listResponse[Role]{Items: pages, Total: total})
}

func (s *Service) handleCreateRole(w http.ResponseWriter, r *http.Request) {
	var req RoleInput
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	role, err := s.CreateRole(r.Context(), appIDOf(r), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, role)
}

func (s *Service) handleGetRole(w http.ResponseWriter, r *http.Request) {
	role, err := s.GetRole(r.Context(), appIDOf(r), chi.URLParam(r, "role_id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, role)
}

func (s *Service) handleUpdateRole(w http.ResponseWriter, r *http.Request) {
	var req RolePatch
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	role, err := s.UpdateRole(r.Context(), appIDOf(r), chi.URLParam(r, "role_id"), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, role)
}

func (s *Service) handleDeleteRole(w http.ResponseWriter, r *http.Request) {
	if err := s.DeleteRole(r.Context(), appIDOf(r), chi.URLParam(r, "role_id")); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// --- bindings ---

func (s *Service) handleListBindings(w http.ResponseWriter, r *http.Request) {
	p, err := pagination.Parse(r, nil, reqctx.TenantID(r.Context()))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	bindings, err := s.ListBindings(r.Context(), appIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	pages, total := pageBindings(bindings, p)
	httpx.JSON(w, http.StatusOK, listResponse[RoleBinding]{Items: pages, Total: total})
}

func (s *Service) handleCreateBinding(w http.ResponseWriter, r *http.Request) {
	var req RoleBinding
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	binding, err := s.CreateBinding(r.Context(), appIDOf(r), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, binding)
}

func (s *Service) handleDeleteBinding(w http.ResponseWriter, r *http.Request) {
	if err := s.DeleteBinding(r.Context(), appIDOf(r), chi.URLParam(r, "binding_id")); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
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
