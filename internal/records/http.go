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
	r.Post("/tables/{table_id}/records", s.handleCreateRecord)
	r.Patch("/tables/{table_id}/records/{record_id}", s.handleUpdateRecord)
	r.Delete("/tables/{table_id}/records/{record_id}", s.handleDeleteRecord)
	r.Post("/tables/{table_id}/records/{record_id}/restore", s.handleRestoreRecord)

	r.Post("/tables/{table_id}/records:batchCreate", s.handleBatchCreate)
	r.Post("/tables/{table_id}/records:batchUpdate", s.handleBatchUpdate)
	r.Post("/tables/{table_id}/records:batchDelete", s.handleBatchDelete)
	r.Post("/tables/{table_id}/records:validate", s.handleValidateRecords)
}

func (s *Service) fail(w http.ResponseWriter, r *http.Request, err error) {
	errs.LogWrite(r.Context(), s.log, w, r, err)
}

func tableIDOf(r *http.Request) string  { return chi.URLParam(r, "table_id") }
func recordIDOf(r *http.Request) string { return chi.URLParam(r, "record_id") }

func (s *Service) handleCreateRecord(w http.ResponseWriter, r *http.Request) {
	var in RecordWrite
	if err := httpx.Decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	record, err := s.CreateRecord(r.Context(), tableIDOf(r), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, record)
}

func (s *Service) handleUpdateRecord(w http.ResponseWriter, r *http.Request) {
	var in RecordWrite
	if err := httpx.Decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	record, err := s.UpdateRecord(r.Context(), tableIDOf(r), recordIDOf(r), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, record)
}

func (s *Service) handleDeleteRecord(w http.ResponseWriter, r *http.Request) {
	version, err := optionalVersion(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.DeleteRecord(r.Context(), tableIDOf(r), recordIDOf(r), version); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (s *Service) handleRestoreRecord(w http.ResponseWriter, r *http.Request) {
	record, err := s.RestoreRecord(r.Context(), tableIDOf(r), recordIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, record)
}

func (s *Service) handleBatchCreate(w http.ResponseWriter, r *http.Request) {
	var in BatchCreateInput
	if err := httpx.Decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	result, err := s.BatchCreate(r.Context(), tableIDOf(r), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
}

func (s *Service) handleBatchUpdate(w http.ResponseWriter, r *http.Request) {
	var in BatchUpdateInput
	if err := httpx.Decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	result, err := s.BatchUpdate(r.Context(), tableIDOf(r), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
}

func (s *Service) handleBatchDelete(w http.ResponseWriter, r *http.Request) {
	var in BatchDeleteInput
	if err := httpx.Decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	result, err := s.BatchDelete(r.Context(), tableIDOf(r), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
}

func (s *Service) handleValidateRecords(w http.ResponseWriter, r *http.Request) {
	var in RecordWrite
	if err := httpx.Decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	result, err := s.ValidateWrite(r.Context(), tableIDOf(r), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, result)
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
