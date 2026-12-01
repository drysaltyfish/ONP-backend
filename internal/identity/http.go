package identity

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Routes describes the identity endpoints. Only the two credential
// endpoints are outside bearer authentication: login and refresh authenticate
// by credential instead.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Post("/auth/login", httpx.Endpoint(s.handleLogin)).Public(),
		httpx.Post("/auth/refresh", httpx.Endpoint(s.handleRefresh)).Public(),
		httpx.Post("/auth/logout", httpx.Endpoint(s.handleLogout)),
		httpx.Get("/auth/me", httpx.Endpoint(s.handleMe)),

		httpx.Get("/tenants", httpx.Endpoint(s.handleListTenants)),
		httpx.Post("/tenants", httpx.Endpoint(s.handleCreateTenant)),
		httpx.Get("/tenants/{tenant_id}", httpx.Endpoint(s.handleGetTenant)),
		httpx.Patch("/tenants/{tenant_id}", httpx.Endpoint(s.handlePatchTenant)),

		httpx.Get("/users", httpx.Endpoint(s.handleListUsers)),
		httpx.Post("/users", httpx.Endpoint(s.handleCreateUser)),
		httpx.Get("/users/{user_id}", httpx.Endpoint(s.handleGetUser)),
		httpx.Patch("/users/{user_id}", httpx.Endpoint(s.handleUpdateUser)),
		httpx.Post("/users/{user_id}/password-reset", httpx.Endpoint(s.handleResetPassword)),

		httpx.Get("/groups", httpx.Endpoint(s.handleListGroups)),
		httpx.Post("/groups", httpx.Endpoint(s.handleCreateGroup)),
		httpx.Get("/groups/{group_id}", httpx.Endpoint(s.handleGetGroup)),
		httpx.Patch("/groups/{group_id}", httpx.Endpoint(s.handleRenameGroup)),
		httpx.Delete("/groups/{group_id}", httpx.Endpoint(s.handleDeleteGroup)),
		httpx.Get("/groups/{group_id}/members", httpx.Endpoint(s.handleGroupMembers)),
		httpx.Post("/groups/{group_id}/members", httpx.Endpoint(s.handleAddGroupMembers)),
		httpx.Delete("/groups/{group_id}/members", httpx.Endpoint(s.handleRemoveGroupMembers)),
	}
}

func (s *Service) handleLogin(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	if req.Username == "" || req.Password == "" {
		return httpx.Result{}, errs.Invalid("username and password are required")
	}
	pair, err := s.Login(r.Context(), req.Username, req.Password, LoginMeta{
		IPHash: httpx.HashIP(httpx.ClientIP(r)),
		UAHash: hashUserAgent(r.UserAgent()),
	})
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: pair}, nil
}

func (s *Service) handleRefresh(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	if req.RefreshToken == "" {
		return httpx.Result{}, errs.Invalid("refresh_token is required")
	}
	pair, err := s.Refresh(r.Context(), req.RefreshToken)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: pair}, nil
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := decodeOptional(r, &req); err != nil {
		return httpx.Result{}, err
	}
	userID := reqctx.UserID(r.Context())
	if userID == "" {
		return httpx.Result{}, errTokenMissing()
	}
	if err := s.Logout(r.Context(), userID, req.RefreshToken); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleMe(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor, err := s.ActorFrom(r.Context())
	if err != nil {
		return httpx.Result{}, err
	}
	me, err := s.Me(r.Context(), actor.UserID)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: me}, nil
}

// --- shared helpers ---

func (s *Service) actor(r *http.Request) (Actor, error) {
	return s.ActorFrom(r.Context())
}

// decodeOptional accepts an absent or empty body.
func decodeOptional(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return errs.Invalid("unable to read request body")
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return errs.Invalid("invalid JSON body")
	}
	return nil
}
