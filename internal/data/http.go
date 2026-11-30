package data

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/go-chi/chi/v5"
)

// Mount registers the app, table and field endpoints under /v1. Every route is
// registered as a flattened path so the root composition can mount several
// slices on the same prefixes.
func (s *Service) Mount(r chi.Router) {
	r.Get("/apps", s.handleListApps)
	r.Post("/apps", s.handleCreateApp)
	r.Get("/apps/{app_id}", s.handleGetApp)
	r.Patch("/apps/{app_id}", s.handleUpdateApp)
	r.Delete("/apps/{app_id}", s.handleDeleteApp)
	r.Post("/apps/{app_id}/restore", s.handleRestoreApp)

	r.Get("/apps/{app_id}/tables", s.handleListTables)
	r.Post("/apps/{app_id}/tables", s.handleCreateTable)

	r.Get("/tables/{table_id}", s.handleGetTable)
	r.Patch("/tables/{table_id}", s.handleUpdateTable)
	r.Delete("/tables/{table_id}", s.handleDeleteTable)
	r.Post("/tables/{table_id}/restore", s.handleRestoreTable)

	r.Get("/tables/{table_id}/fields", s.handleListFields)
	r.Post("/tables/{table_id}/fields", s.handleCreateField)
	r.Post("/tables/{table_id}/fields/reorder", s.handleReorderFields)
	r.Patch("/tables/{table_id}/fields/{field_id}", s.handleUpdateField)
	r.Delete("/tables/{table_id}/fields/{field_id}", s.handleDeleteField)
	r.Post("/tables/{table_id}/fields/{field_id}/restore", s.handleRestoreField)
}

type appListResponse struct {
	Items []App `json:"items"`
	Total int   `json:"total"`
}

type tableListResponse struct {
	Items []Table `json:"items"`
}

type fieldListResponse struct {
	Items []Field `json:"items"`
}

func (s *Service) fail(w http.ResponseWriter, r *http.Request, err error) {
	errs.LogWrite(r.Context(), s.log, w, r, err)
}

func appIDOf(r *http.Request) string   { return chi.URLParam(r, "app_id") }
func tableIDOf(r *http.Request) string { return chi.URLParam(r, "table_id") }
func fieldIDOf(r *http.Request) string { return chi.URLParam(r, "field_id") }

// pageLimits returns the page cap provider of the configuration service.
func (s *Service) pageLimits() pagination.LimitProvider {
	if s.config == nil {
		return nil
	}
	return s.config.Limits()
}

// --- apps ---

func (s *Service) handleListApps(w http.ResponseWriter, r *http.Request) {
	p, err := pagination.Parse(r, s.pageLimits(), reqctx.TenantID(r.Context()))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	offset := 0
	if p.Offset != nil {
		offset = *p.Offset
	}
	apps, total, err := s.ListApps(r.Context(), p.Limit, offset)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, appListResponse{Items: apps, Total: total})
}

func (s *Service) handleCreateApp(w http.ResponseWriter, r *http.Request) {
	var in AppInput
	if err := httpx.Decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	app, err := s.CreateApp(r.Context(), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, app)
}

func (s *Service) handleGetApp(w http.ResponseWriter, r *http.Request) {
	app, err := s.GetApp(r.Context(), appIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, app)
}

func (s *Service) handleUpdateApp(w http.ResponseWriter, r *http.Request) {
	var patch AppPatch
	if err := httpx.Decode(w, r, &patch); err != nil {
		s.fail(w, r, err)
		return
	}
	app, err := s.UpdateApp(r.Context(), appIDOf(r), patch)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, app)
}

func (s *Service) handleDeleteApp(w http.ResponseWriter, r *http.Request) {
	if err := s.DeleteApp(r.Context(), appIDOf(r)); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (s *Service) handleRestoreApp(w http.ResponseWriter, r *http.Request) {
	app, err := s.RestoreApp(r.Context(), appIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, app)
}

// unusedConfigsvc keeps the import meaningful when the limits provider is
// wired later; it is removed once the config service is always present.
var _ = configsvc.KeyAppCount
