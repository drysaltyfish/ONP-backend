package identity

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
)

// PublicPaths reports the endpoints that must be reachable without a bearer
// token. Login and refresh authenticate by credential instead.
func (s *Service) PublicPaths() func(*http.Request) bool {
	return func(r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		switch r.URL.Path {
		case "/v1/auth/login", "/v1/auth/refresh":
			return true
		}
		return false
	}
}

// Mount registers every identity route on the versioned router.
func (s *Service) Mount(r chi.Router) {
	r.Route("/auth", func(r chi.Router) {
		r.Post("/login", httpx.Endpoint(s.handleLogin))
		r.Post("/refresh", httpx.Endpoint(s.handleRefresh))
		r.Post("/logout", httpx.Endpoint(s.handleLogout))
		r.Get("/me", httpx.Endpoint(s.handleMe))
	})
	r.Route("/tenants", func(r chi.Router) {
		r.Get("/", httpx.Endpoint(s.handleListTenants))
		r.Post("/", httpx.Endpoint(s.handleCreateTenant))
		r.Get("/{tenant_id}", httpx.Endpoint(s.handleGetTenant))
		r.Patch("/{tenant_id}", httpx.Endpoint(s.handlePatchTenant))
	})
	r.Route("/users", func(r chi.Router) {
		r.Get("/", httpx.Endpoint(s.handleListUsers))
		r.Post("/", httpx.Endpoint(s.handleCreateUser))
		r.Get("/{user_id}", httpx.Endpoint(s.handleGetUser))
		r.Patch("/{user_id}", httpx.Endpoint(s.handleUpdateUser))
		r.Post("/{user_id}/password-reset", httpx.Endpoint(s.handleResetPassword))
	})
	r.Route("/groups", func(r chi.Router) {
		r.Get("/", httpx.Endpoint(s.handleListGroups))
		r.Post("/", httpx.Endpoint(s.handleCreateGroup))
		r.Get("/{group_id}", httpx.Endpoint(s.handleGetGroup))
		r.Patch("/{group_id}", httpx.Endpoint(s.handleRenameGroup))
		r.Delete("/{group_id}", httpx.Endpoint(s.handleDeleteGroup))
		r.Get("/{group_id}/members", httpx.Endpoint(s.handleGroupMembers))
		r.Post("/{group_id}/members", httpx.Endpoint(s.handleAddGroupMembers))
		r.Delete("/{group_id}/members", httpx.Endpoint(s.handleRemoveGroupMembers))
	})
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

func pageParams(r *http.Request) (pagination.Params, error) {
	return pagination.Parse(r, nil, reqctx.TenantID(r.Context()))
}

type listResponse[T any] struct {
	Items []T `json:"items"`
	Total int `json:"total"`
}
