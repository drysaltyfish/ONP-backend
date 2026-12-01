package data

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
)

// Mount registers the app, table and field endpoints under /v1. Every route is
// registered as a flattened path so the root composition can mount several
// slices on the same prefixes.
func (s *Service) Mount(r chi.Router) {
	r.Get("/apps", httpx.Endpoint(s.handleListApps))
	r.Post("/apps", httpx.Endpoint(s.handleCreateApp))
	r.Get("/apps/{app_id}", httpx.Endpoint(s.handleGetApp))
	r.Patch("/apps/{app_id}", httpx.Endpoint(s.handleUpdateApp))
	r.Delete("/apps/{app_id}", httpx.Endpoint(s.handleDeleteApp))
	r.Post("/apps/{app_id}/restore", httpx.Endpoint(s.handleRestoreApp))

	r.Get("/apps/{app_id}/tables", httpx.Endpoint(s.handleListTables))
	r.Post("/apps/{app_id}/tables", httpx.Endpoint(s.handleCreateTable))

	r.Get("/tables/{table_id}", httpx.Endpoint(s.handleGetTable))
	r.Patch("/tables/{table_id}", httpx.Endpoint(s.handleUpdateTable))
	r.Delete("/tables/{table_id}", httpx.Endpoint(s.handleDeleteTable))
	r.Post("/tables/{table_id}/restore", httpx.Endpoint(s.handleRestoreTable))

	r.Get("/tables/{table_id}/fields", httpx.Endpoint(s.handleListFields))
	r.Post("/tables/{table_id}/fields", httpx.Endpoint(s.handleCreateField))
	r.Post("/tables/{table_id}/fields/reorder", httpx.Endpoint(s.handleReorderFields))
	r.Patch("/tables/{table_id}/fields/{field_id}", httpx.Endpoint(s.handleUpdateField))
	r.Delete("/tables/{table_id}/fields/{field_id}", httpx.Endpoint(s.handleDeleteField))
	r.Post("/tables/{table_id}/fields/{field_id}/restore", httpx.Endpoint(s.handleRestoreField))
}

// pageOf returns the slice window an offset request selects. The items-only
// lists report no total, so the window is clamped to the list bounds: an
// offset past the end is an empty page rather than an error.
func pageOf[T any](items []T, p pagination.OffsetRequest) []T {
	start := min(p.Offset, len(items))
	end := min(start+p.Limit, len(items))
	return items[start:end]
}

// pageLimits returns the page cap provider of the configuration service.
func (s *Service) pageLimits() pagination.LimitProvider {
	if s.config == nil {
		return nil
	}
	return s.config.Limits()
}

// --- apps ---

func (s *Service) handleListApps(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	p, err := pagination.Offset(r, s.pageLimits(), reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	apps, total, err := s.ListApps(r.Context(), p.Limit, p.Offset)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewOffsetPage(apps, total)}, nil
}

func (s *Service) handleCreateApp(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in AppInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	app, err := s.CreateApp(r.Context(), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: app}, nil
}

func (s *Service) handleGetApp(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	app, err := s.GetApp(r.Context(), httpx.PathParam(r, "app_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: app}, nil
}

func (s *Service) handleUpdateApp(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var patch AppPatch
	if err := httpx.Decode(w, r, &patch); err != nil {
		return httpx.Result{}, err
	}
	app, err := s.UpdateApp(r.Context(), httpx.PathParam(r, "app_id"), patch)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: app}, nil
}

func (s *Service) handleDeleteApp(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if err := s.DeleteApp(r.Context(), httpx.PathParam(r, "app_id")); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleRestoreApp(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	app, err := s.RestoreApp(r.Context(), httpx.PathParam(r, "app_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: app}, nil
}

// unusedConfigsvc keeps the import meaningful when the limits provider is
// wired later; it is removed once the config service is always present.
var _ = configsvc.KeyAppCount
