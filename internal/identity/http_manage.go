package identity

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
)

// --- tenants ---

func (s *Service) handleCreateTenant(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	var req CreateTenantRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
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
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: tenant}, nil
}

func (s *Service) handleListTenants(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	p, err := pagination.Offset(r, s.pageLimits, reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	items, total, err := s.ListTenants(r.Context(), actor, p.Limit, p.Offset)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewOffsetPage(items, total)}, nil
}

func (s *Service) handleGetTenant(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	tenant, err := s.GetTenant(r.Context(), actor, httpx.PathParam(r, "tenant_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: tenant}, nil
}

func (s *Service) handlePatchTenant(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	var req PatchTenantRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	tenant, err := s.UpdateTenant(r.Context(), actor, httpx.PathParam(r, "tenant_id"), req)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: tenant}, nil
}

// --- users ---

func (s *Service) handleCreateUser(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	var req CreateUserRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	user, err := s.CreateUser(r.Context(), actor, req)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: user}, nil
}

func (s *Service) handleListUsers(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	p, err := pagination.Offset(r, s.pageLimits, reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	items, total, err := s.ListUsers(r.Context(), actor, p.Limit, p.Offset)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewOffsetPage(items, total)}, nil
}

func (s *Service) handleGetUser(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	user, err := s.GetUser(r.Context(), actor, httpx.PathParam(r, "user_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: user}, nil
}

func (s *Service) handleUpdateUser(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	var req PatchUserRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	user, err := s.UpdateUser(r.Context(), actor, httpx.PathParam(r, "user_id"), req)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: user}, nil
}

func (s *Service) handleResetPassword(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	var req struct {
		NewPassword string `json:"new_password"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	if err := s.ResetPassword(r.Context(), actor, httpx.PathParam(r, "user_id"), req.NewPassword); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

// --- groups ---

func (s *Service) handleCreateGroup(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	group, err := s.CreateGroup(r.Context(), actor, req.Name)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: group}, nil
}

func (s *Service) handleListGroups(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	p, err := pagination.Offset(r, s.pageLimits, reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	items, total, err := s.ListGroups(r.Context(), actor, p.Limit, p.Offset)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewOffsetPage(items, total)}, nil
}

func (s *Service) handleGetGroup(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	group, err := s.GetGroup(r.Context(), actor, httpx.PathParam(r, "group_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: group}, nil
}

func (s *Service) handleRenameGroup(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	group, err := s.RenameGroup(r.Context(), actor, httpx.PathParam(r, "group_id"), req.Name)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: group}, nil
}

func (s *Service) handleDeleteGroup(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	if err := s.DeleteGroup(r.Context(), actor, httpx.PathParam(r, "group_id")); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleGroupMembers(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	members, err := s.GroupMembers(r.Context(), actor, httpx.PathParam(r, "group_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewOffsetPage(members, len(members))}, nil
}

func (s *Service) handleAddGroupMembers(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	result, err := s.AddGroupMembers(r.Context(), actor, httpx.PathParam(r, "group_id"), req.UserIDs)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: result}, nil
}

func (s *Service) handleRemoveGroupMembers(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.actor(r)
	if err != nil {
		return httpx.Result{}, err
	}
	var req struct {
		UserIDs []string `json:"user_ids"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	if err := s.RemoveGroupMembers(r.Context(), actor, httpx.PathParam(r, "group_id"), req.UserIDs); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}
