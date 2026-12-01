package records

import (
	"net/http"
	"strconv"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/go-chi/chi/v5"
)

// Mount registers the record write endpoints under /v1. Every route is a
// flattened path so the root composition can mount several slices on the same
// prefixes.
func (s *Service) Mount(r chi.Router) {
	r.Post("/tables/{table_id}/records", httpx.Endpoint(s.handleCreateRecord))
	r.Patch("/tables/{table_id}/records/{record_id}", httpx.Endpoint(s.handleUpdateRecord))
	r.Delete("/tables/{table_id}/records/{record_id}", httpx.Endpoint(s.handleDeleteRecord))
	r.Post("/tables/{table_id}/records/{record_id}/restore", httpx.Endpoint(s.handleRestoreRecord))

	r.Post("/tables/{table_id}/records:batchCreate", httpx.Endpoint(s.handleBatchCreate))
	r.Post("/tables/{table_id}/records:batchUpdate", httpx.Endpoint(s.handleBatchUpdate))
	r.Post("/tables/{table_id}/records:batchDelete", httpx.Endpoint(s.handleBatchDelete))
	r.Post("/tables/{table_id}/records:validate", httpx.Endpoint(s.handleValidateRecords))
}

func (s *Service) handleCreateRecord(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in RecordWrite
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	record, err := s.CreateRecord(r.Context(), httpx.PathParam(r, "table_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: record}, nil
}

func (s *Service) handleUpdateRecord(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in RecordWrite
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	record, err := s.UpdateRecord(r.Context(), httpx.PathParam(r, "table_id"), httpx.PathParam(r, "record_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: record}, nil
}

func (s *Service) handleDeleteRecord(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	version, err := optionalVersion(r)
	if err != nil {
		return httpx.Result{}, err
	}
	if err := s.DeleteRecord(r.Context(), httpx.PathParam(r, "table_id"), httpx.PathParam(r, "record_id"), version); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleRestoreRecord(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	record, err := s.RestoreRecord(r.Context(), httpx.PathParam(r, "table_id"), httpx.PathParam(r, "record_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: record}, nil
}

func (s *Service) handleBatchCreate(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in BatchCreateInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	result, err := s.BatchCreate(r.Context(), httpx.PathParam(r, "table_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: result}, nil
}

func (s *Service) handleBatchUpdate(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in BatchUpdateInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	result, err := s.BatchUpdate(r.Context(), httpx.PathParam(r, "table_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: result}, nil
}

func (s *Service) handleBatchDelete(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in BatchDeleteInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	result, err := s.BatchDelete(r.Context(), httpx.PathParam(r, "table_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: result}, nil
}

func (s *Service) handleValidateRecords(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in RecordWrite
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	result, err := s.ValidateWrite(r.Context(), httpx.PathParam(r, "table_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: result}, nil
}

// optionalVersion reads the optional ?version= guard of a delete.
func optionalVersion(r *http.Request) (*int64, error) {
	raw := r.URL.Query().Get("version")
	if raw == "" {
		return nil, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value < 1 {
		return nil, errs.Invalid("version must be a positive integer")
	}
	return &value, nil
}
