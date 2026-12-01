package data

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

func (s *Service) handleListTables(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	p, err := pagination.Offset(r, s.pageLimits(), reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	tables, err := s.ListTables(r.Context(), httpx.PathParam(r, "app_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	// The list is declared as an offset collection, so the page carries the
	// total: a truncated page without it would hide the remaining tables.
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewOffsetPage(pageOf(tables, p), len(tables))}, nil
}

func (s *Service) handleCreateTable(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in TableInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	table, err := s.CreateTable(r.Context(), httpx.PathParam(r, "app_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: table}, nil
}

func (s *Service) handleGetTable(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	table, err := s.GetTable(r.Context(), httpx.PathParam(r, "table_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: table}, nil
}

func (s *Service) handleUpdateTable(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var patch TablePatch
	if err := httpx.Decode(w, r, &patch); err != nil {
		return httpx.Result{}, err
	}
	table, err := s.UpdateTable(r.Context(), httpx.PathParam(r, "table_id"), patch)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: table}, nil
}

func (s *Service) handleDeleteTable(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if err := s.DeleteTable(r.Context(), httpx.PathParam(r, "table_id")); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleRestoreTable(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	table, err := s.RestoreTable(r.Context(), httpx.PathParam(r, "table_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: table}, nil
}
