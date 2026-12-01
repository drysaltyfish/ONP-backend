package configsvc

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Routes describes the platform configuration, limits, feature and usage
// administration endpoints.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/admin/config", httpx.Endpoint(s.handleReadGlobal)),
		httpx.Put("/admin/config", httpx.Endpoint(s.handleWriteGlobal)),
		httpx.Get("/admin/config/versions", httpx.Endpoint(s.handleVersions)),
		httpx.Post("/admin/config:rollback", httpx.Endpoint(s.handleRollback)),
		httpx.Get("/admin/tenants/{tenant_id}/config", httpx.Endpoint(s.handleReadTenant)),
		httpx.Put("/admin/tenants/{tenant_id}/config", httpx.Endpoint(s.handleWriteTenant)),
		httpx.Get("/admin/features", httpx.Endpoint(s.handleFeatures)),
		httpx.Put("/admin/features", httpx.Endpoint(s.handleSetFeature)),
		httpx.Get("/admin/limits", httpx.Endpoint(s.handleReadLimits)),
		httpx.Put("/admin/limits", httpx.Endpoint(s.handleWriteLimits)),
		httpx.Get("/admin/usage", httpx.Endpoint(s.handleUsage)),
	}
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

func (s *Service) handleReadGlobal(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	entries, err := s.ReadGlobal(r.Context(), ActorFrom(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: entriesResponse{Items: entries}}, nil
}

func (s *Service) handleWriteGlobal(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var req writeRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	entries, err := s.SetGlobal(r.Context(), ActorFrom(r.Context()), req.Items)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: entriesResponse{Items: entries}}, nil
}

func (s *Service) handleReadTenant(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	entries, err := s.ReadTenant(r.Context(), ActorFrom(r.Context()), httpx.PathParam(r, "tenant_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: entriesResponse{Items: entries}}, nil
}

func (s *Service) handleWriteTenant(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var req writeRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	entries, err := s.SetTenant(r.Context(), ActorFrom(r.Context()), httpx.PathParam(r, "tenant_id"), req.Items)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: entriesResponse{Items: entries}}, nil
}

func (s *Service) handleVersions(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	scope, tenantID, err := scopeFromQuery(r)
	if err != nil {
		return httpx.Result{}, err
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil || n < 1 {
			return httpx.Result{}, errs.Invalid("limit must be a positive integer")
		}
		limit = n
	}
	versions, err := s.Versions(r.Context(), ActorFrom(r.Context()), scope, tenantID, limit)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: versionsResponse{Items: versions}}, nil
}

func (s *Service) handleRollback(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var req rollbackRequest
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	if req.Version <= 0 {
		return httpx.Result{}, errs.Invalid("version is required")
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
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: rollbackResponse{Items: entries, Version: version}}, nil
}

func (s *Service) handleFeatures(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor := ActorFrom(r.Context())
	if err := requireAdmin(actor); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: struct {
		Items []Feature `json:"items"`
	}{Items: s.Features(reqctx.TenantID(r.Context()))}}, nil
}

func (s *Service) handleSetFeature(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var req struct {
		Feature string `json:"feature"`
		Enabled bool   `json:"enabled"`
	}
	if err := httpx.Decode(w, r, &req); err != nil {
		return httpx.Result{}, err
	}
	if req.Feature == "" {
		return httpx.Result{}, errs.Invalid("feature is required")
	}
	if err := s.SetFeature(r.Context(), ActorFrom(r.Context()), req.Feature, req.Enabled); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleReadLimits(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	tenantID, err := s.limitTarget(r, false)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: s.limitView(tenantID)}, nil
}

func (s *Service) handleWriteLimits(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	tenantID, err := s.limitTarget(r, true)
	if err != nil {
		return httpx.Result{}, err
	}
	var body map[string]json.RawMessage
	if err := httpx.Decode(w, r, &body); err != nil {
		return httpx.Result{}, err
	}
	items := make([]Item, 0, len(body))
	for key, value := range body {
		if !strings.HasPrefix(key, "limit.") {
			return httpx.Result{}, invalidValue(key, "not a limit key")
		}
		items = append(items, Item{Key: key, Value: value})
	}
	if tenantID == "" {
		if _, err := s.SetGlobal(r.Context(), ActorFrom(r.Context()), items); err != nil {
			return httpx.Result{}, err
		}
	} else if _, err := s.SetTenant(r.Context(), ActorFrom(r.Context()), tenantID, items); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleUsage(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	actor := ActorFrom(r.Context())
	if err := requireAdmin(actor); err != nil {
		return httpx.Result{}, err
	}
	tenantID := reqctx.TenantID(r.Context())
	if q := r.URL.Query().Get("tenant_id"); q != "" {
		if !actor.IsPlatformAdmin() && q != tenantID {
			return httpx.Result{}, errScopeInsufficient()
		}
		tenantID = q
	}
	usage, err := s.limits.Usage(r.Context(), tenantID)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: usage}, nil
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
