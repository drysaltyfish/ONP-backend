package identity

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
)

// --- tenants ---

func (s *Service) handleCreateTenant(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var req CreateTenantRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	// The idempotency record is committed inside the same transaction as the
	// tenant and its administrator.
	complete := func(ctx context.Context, tx pgx.Tx, tenant Tenant) error {
		body, err := json.Marshal(tenant)
		if err != nil {
			return err
		}
		return idempotency.CompleteInTx(ctx, tx, http.StatusCreated, body)
	}
	tenant, err := s.CreateTenant(r.Context(), actor, req, complete)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, tenant)
}

func (s *Service) handleListTenants(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	p, err := pageParams(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items, total, err := s.ListTenants(r.Context(), actor, p.Limit, offsetOf(p))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, listResponse[Tenant]{Items: items, Total: total})
}

func (s *Service) handleGetTenant(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	tenant, err := s.GetTenant(r.Context(), actor, chi.URLParam(r, "tenant_id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, tenant)
}

func (s *Service) handlePatchTenant(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var req PatchTenantRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	tenant, err := s.UpdateTenant(r.Context(), actor, chi.URLParam(r, "tenant_id"), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, tenant)
}

// --- users ---

func (s *Service) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var req CreateUserRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	user, err := s.CreateUser(r.Context(), actor, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, user)
}

func (s *Service) handleListUsers(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	p, err := pageParams(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items, total, err := s.ListUsers(r.Context(), actor, p.Limit, offsetOf(p))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, listResponse[User]{Items: items, Total: total})
}

func (s *Service) handleGetUser(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	user, err := s.GetUser(r.Context(), actor, chi.URLParam(r, "user_id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, user)
}

func (s *Service) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var req PatchUserRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	user, err := s.UpdateUser(r.Context(), actor, chi.URLParam(r, "user_id"), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, user)
}

func (s *Service) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var req struct {
		NewPassword string `json:"new_password"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.ResetPassword(r.Context(), actor, chi.URLParam(r, "user_id"), req.NewPassword); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
}

// --- groups ---

func (s *Service) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	group, err := s.CreateGroup(r.Context(), actor, req.Name)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, group)
}

func (s *Service) handleListGroups(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	p, err := pageParams(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	items, total, err := s.ListGroups(r.Context(), actor, p.Limit, offsetOf(p))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, listResponse[Group]{Items: items, Total: total})
}

func (s *Service) handleGetGroup(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	group, err := s.GetGroup(r.Context(), actor, chi.URLParam(r, "group_id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, group)
}

func (s *Service) handleRenameGroup(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	group, err := s.RenameGroup(r.Context(), actor, chi.URLParam(r, "group_id"), req.Name)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, group)
}

func (s *Service) handleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.DeleteGroup(r.Context(), actor, chi.URLParam(r, "group_id")); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (s *Service) handleGroupMembers(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	members, err := s.GroupMembers(r.Context(), actor, chi.URLParam(r, "group_id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, listResponse[User]{Items: members, Total: len(members)})
}

func (s *Service) handleAddGroupMembers(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	result, err := s.AddGroupMembers(r.Context(), actor, chi.URLParam(r, "group_id"), req.UserIDs)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
}

func (s *Service) handleRemoveGroupMembers(w http.ResponseWriter, r *http.Request) {
	actor, err := s.actor(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.RemoveGroupMembers(r.Context(), actor, chi.URLParam(r, "group_id"), req.UserIDs); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func offsetOf(p pagination.Params) int {
	if p.Offset == nil {
		return 0
	}
	return *p.Offset
}
