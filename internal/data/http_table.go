package data

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
)

func (s *Service) handleListTables(w http.ResponseWriter, r *http.Request) {
	tables, err := s.ListTables(r.Context(), appIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, tableListResponse{Items: tables})
}

func (s *Service) handleCreateTable(w http.ResponseWriter, r *http.Request) {
	var in TableInput
	if err := httpx.Decode(w, r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	table, err := s.CreateTable(r.Context(), appIDOf(r), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, table)
}

func (s *Service) handleGetTable(w http.ResponseWriter, r *http.Request) {
	table, err := s.GetTable(r.Context(), tableIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, table)
}

func (s *Service) handleUpdateTable(w http.ResponseWriter, r *http.Request) {
	var patch TablePatch
	if err := httpx.Decode(w, r, &patch); err != nil {
		s.fail(w, r, err)
		return
	}
	table, err := s.UpdateTable(r.Context(), tableIDOf(r), patch)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, table)
}

func (s *Service) handleDeleteTable(w http.ResponseWriter, r *http.Request) {
	if err := s.DeleteTable(r.Context(), tableIDOf(r)); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (s *Service) handleRestoreTable(w http.ResponseWriter, r *http.Request) {
	table, err := s.RestoreTable(r.Context(), tableIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, table)
}
