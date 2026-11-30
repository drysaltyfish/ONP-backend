package data

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
)

func (s *Service) handleListFields(w http.ResponseWriter, r *http.Request) {
	fields, err := s.ListFields(r.Context(), tableIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, fieldListResponse{Items: fields})
}

func (s *Service) handleCreateField(w http.ResponseWriter, r *http.Request) {
	var in FieldInput
	if err := httpx.Decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	field, err := s.CreateField(r.Context(), tableIDOf(r), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, field)
}

func (s *Service) handleUpdateField(w http.ResponseWriter, r *http.Request) {
	var patch FieldPatch
	if err := httpx.Decode(w, r, &patch); err != nil {
		s.fail(w, r, err)
		return
	}
	field, err := s.UpdateField(r.Context(), tableIDOf(r), fieldIDOf(r), patch)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, field)
}

func (s *Service) handleDeleteField(w http.ResponseWriter, r *http.Request) {
	if err := s.DeleteField(r.Context(), tableIDOf(r), fieldIDOf(r)); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (s *Service) handleRestoreField(w http.ResponseWriter, r *http.Request) {
	field, err := s.RestoreField(r.Context(), tableIDOf(r), fieldIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, field)
}

func (s *Service) handleReorderFields(w http.ResponseWriter, r *http.Request) {
	var in ReorderInput
	if err := httpx.Decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	fields, err := s.ReorderFields(r.Context(), tableIDOf(r), in.FieldIDs)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, fields)
}
