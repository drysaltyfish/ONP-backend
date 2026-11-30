package identity

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"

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
		r.Post("/login", s.handleLogin)
		r.Post("/refresh", s.handleRefresh)
		r.Post("/logout", s.handleLogout)
		r.Get("/me", s.handleMe)
	})
	r.Route("/tenants", func(r chi.Router) {
		r.Get("/", s.handleListTenants)
		r.Post("/", s.handleCreateTenant)
		r.Get("/{tenant_id}", s.handleGetTenant)
		r.Patch("/{tenant_id}", s.handlePatchTenant)
	})
	r.Route("/users", func(r chi.Router) {
		r.Get("/", s.handleListUsers)
		r.Post("/", s.handleCreateUser)
		r.Get("/{user_id}", s.handleGetUser)
		r.Patch("/{user_id}", s.handleUpdateUser)
		r.Post("/{user_id}/password-reset", s.handleResetPassword)
	})
	r.Route("/groups", func(r chi.Router) {
		r.Get("/", s.handleListGroups)
		r.Post("/", s.handleCreateGroup)
		r.Get("/{group_id}", s.handleGetGroup)
		r.Patch("/{group_id}", s.handleRenameGroup)
		r.Delete("/{group_id}", s.handleDeleteGroup)
		r.Get("/{group_id}/members", s.handleGroupMembers)
		r.Post("/{group_id}/members", s.handleAddGroupMembers)
		r.Delete("/{group_id}/members", s.handleRemoveGroupMembers)
	})
}

func (s *Service) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if req.Username == "" || req.Password == "" {
		s.fail(w, r, errs.Invalid("username and password are required"))
		return
	}
	pair, err := s.Login(r.Context(), req.Username, req.Password, LoginMeta{
		IPHash: httpx.HashIP(httpx.ClientIP(r)),
		UAHash: hashUserAgent(r.UserAgent()),
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, pair)
}

func (s *Service) handleRefresh(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if req.RefreshToken == "" {
		s.fail(w, r, errs.Invalid("refresh_token is required"))
		return
	}
	pair, err := s.Refresh(r.Context(), req.RefreshToken)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, pair)
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := decodeOptional(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	userID := reqctx.UserID(r.Context())
	if userID == "" {
		s.fail(w, r, errTokenMissing())
		return
	}
	if err := s.Logout(r.Context(), userID, req.RefreshToken); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (s *Service) handleMe(w http.ResponseWriter, r *http.Request) {
	actor, err := s.ActorFrom(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	me, err := s.Me(r.Context(), actor.UserID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, me)
}

// --- shared helpers ---

func (s *Service) fail(w http.ResponseWriter, r *http.Request, err error) {
	if e, ok := errs.As(err); ok && e.Code == "auth.account_locked" {
		if sec, ok := e.Details["retry_after"]; ok {
			if n, ok := sec.(int); ok {
				w.Header().Set("Retry-After", strconv.Itoa(n))
			}
		}
	}
	errs.LogWrite(r.Context(), s.log, w, r, err)
}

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
