package configsvc

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
)

// Mount registers the platform configuration, limits, feature and usage
// administration endpoints on the versioned router.
func (s *Service) Mount(r chi.Router) {
	r.Route("/admin", func(r chi.Router) {
		r.Get("/config", s.handleReadGlobal)
		r.Put("/config", s.handleWriteGlobal)
		r.Get("/config/versions", s.handleVersions)
		r.Post("/config:rollback", s.handleRollback)
		r.Route("/tenants/{tenant_id}", func(r chi.Router) {
			r.Get("/config", s.handleReadTenant)
			r.Put("/config", s.handleWriteTenant)
		})
		r.Get("/features", s.handleFeatures)
		r.Put("/features", s.handleSetFeature)
		r.Get("/limits", s.handleReadLimits)
		r.Put("/limits", s.handleWriteLimits)
		r.Get("/usage", s.handleUsage)
	})
}

type writeRequest struct {
	Items []Item `json:"items"`
}

type entriesResponse struct {
	Items []Entry `json:"items"`
}

type versionsResponse struct {
	Items []Version `json:"items"`
}

type rollbackRequest struct {
	Version  int64  `json:"version"`
	Scope    string `json:"scope"`
	TenantID string `json:"tenant_id"`
}

type rollbackResponse struct {
	Items   []Entry `json:"items"`
	Version int64   `json:"version"`
}

func (s *Service) handleReadGlobal(w http.ResponseWriter, r *http.Request) {
	entries, err := s.ReadGlobal(r.Context(), ActorFrom(r.Context()))
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, entriesResponse{Items: entries})
}

func (s *Service) handleWriteGlobal(w http.ResponseWriter, r *http.Request) {
	var req writeRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	entries, err := s.SetGlobal(r.Context(), ActorFrom(r.Context()), req.Items)
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, entriesResponse{Items: entries})
}

func (s *Service) handleReadTenant(w http.ResponseWriter, r *http.Request) {
	entries, err := s.ReadTenant(r.Context(), ActorFrom(r.Context()), chi.URLParam(r, "tenant_id"))
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, entriesResponse{Items: entries})
}

func (s *Service) handleWriteTenant(w http.ResponseWriter, r *http.Request) {
	var req writeRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	entries, err := s.SetTenant(r.Context(), ActorFrom(r.Context()), chi.URLParam(r, "tenant_id"), req.Items)
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, entriesResponse{Items: entries})
}

func (s *Service) handleVersions(w http.ResponseWriter, r *http.Request) {
	scope, tenantID, err := scopeFromQuery(r)
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil || n < 1 {
			errs.LogWrite(r.Context(), s.log, w, r, errs.Invalid("limit must be a positive integer"))
			return
		}
		limit = n
	}
	versions, err := s.Versions(r.Context(), ActorFrom(r.Context()), scope, tenantID, limit)
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, versionsResponse{Items: versions})
}

func (s *Service) handleRollback(w http.ResponseWriter, r *http.Request) {
	var req rollbackRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	if req.Version <= 0 {
		errs.LogWrite(r.Context(), s.log, w, r, errs.Invalid("version is required"))
		return
	}
	scope := req.Scope
	if scope == "" {
		if req.TenantID != "" {
			scope = ScopeTenant
		} else {
			scope = ScopeGlobal
		}
	}
	entries, version, err := s.Rollback(r.Context(), ActorFrom(r.Context()), scope, req.TenantID, req.Version)
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, rollbackResponse{Items: entries, Version: version})
}

func (s *Service) handleFeatures(w http.ResponseWriter, r *http.Request) {
	actor := ActorFrom(r.Context())
	if err := requireAdmin(actor); err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, struct {
		Items []Feature `json:"items"`
	}{Items: s.Features(reqctx.TenantID(r.Context()))})
}

func (s *Service) handleSetFeature(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Feature string `json:"feature"`
		Enabled bool   `json:"enabled"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	if req.Feature == "" {
		errs.LogWrite(r.Context(), s.log, w, r, errs.Invalid("feature is required"))
		return
	}
	if err := s.SetFeature(r.Context(), ActorFrom(r.Context()), req.Feature, req.Enabled); err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (s *Service) handleReadLimits(w http.ResponseWriter, r *http.Request) {
	tenantID, err := s.limitTarget(r, false)
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, s.limitView(tenantID))
}

func (s *Service) handleWriteLimits(w http.ResponseWriter, r *http.Request) {
	tenantID, err := s.limitTarget(r, true)
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	var body map[string]json.RawMessage
	if err := httpx.Decode(w, r, &body); err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	items := make([]Item, 0, len(body))
	for key, value := range body {
		if !strings.HasPrefix(key, "limit.") {
			errs.LogWrite(r.Context(), s.log, w, r, invalidValue(key, "not a limit key"))
			return
		}
		items = append(items, Item{Key: key, Value: value})
	}
	if tenantID == "" {
		if _, err := s.SetGlobal(r.Context(), ActorFrom(r.Context()), items); err != nil {
			errs.LogWrite(r.Context(), s.log, w, r, err)
			return
		}
	} else if _, err := s.SetTenant(r.Context(), ActorFrom(r.Context()), tenantID, items); err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (s *Service) handleUsage(w http.ResponseWriter, r *http.Request) {
	actor := ActorFrom(r.Context())
	if err := requireAdmin(actor); err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	tenantID := reqctx.TenantID(r.Context())
	if q := r.URL.Query().Get("tenant_id"); q != "" {
		if !actor.IsPlatformAdmin() && q != tenantID {
			errs.LogWrite(r.Context(), s.log, w, r, errScopeInsufficient())
			return
		}
		tenantID = q
	}
	usage, err := s.limits.Usage(r.Context(), tenantID)
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, usage)
}

// limitTarget resolves which scope an admin limits call addresses.
func (s *Service) limitTarget(r *http.Request, write bool) (string, error) {
	actor := ActorFrom(r.Context())
	if err := requireAdmin(actor); err != nil {
		return "", err
	}
	tenantID := reqctx.TenantID(r.Context())
	if q := r.URL.Query().Get("tenant_id"); q != "" {
		if !actor.IsPlatformAdmin() {
			if q != tenantID {
				return "", errScopeInsufficient()
			}
		}
		tenantID = q
	}
	if tenantID == "" && !actor.IsPlatformAdmin() {
		return "", errScopeInsufficient()
	}
	if write && tenantID != "" && !actor.IsPlatformAdmin() && !actor.IsTenantAdmin() {
		return "", errScopeInsufficient()
	}
	return tenantID, nil
}

// limitView projects the effective limit.* snapshot as a flat integer map.
func (s *Service) limitView(tenantID string) map[string]int64 {
	snap := s.Snapshot(tenantID)
	out := map[string]int64{}
	for _, key := range s.registry.Keys() {
		if strings.HasPrefix(key, "limit.") {
			out[key] = snap.Int(key)
		}
	}
	return out
}

func requireAdmin(actor Actor) error {
	if actor.IsPlatformAdmin() || actor.IsTenantAdmin() {
		return nil
	}
	return errScopeInsufficient()
}

func scopeFromQuery(r *http.Request) (string, string, error) {
	tenantID := r.URL.Query().Get("tenant_id")
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		if tenantID != "" {
			scope = ScopeTenant
		} else {
			scope = ScopeGlobal
		}
	}
	if scope != ScopeGlobal && scope != ScopeTenant {
		return "", "", invalidBatch([]map[string]any{{"field": "scope", "reason": "scope must be global or tenant"}})
	}
	if scope == ScopeTenant && tenantID == "" {
		return "", "", invalidBatch([]map[string]any{{"field": "tenant_id", "reason": "tenant scope requires tenant_id"}})
	}
	return scope, tenantID, nil
}
