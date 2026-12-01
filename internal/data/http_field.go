package data

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

func (s *Service) handleListFields(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	p, err := pagination.Offset(r, s.pageLimits(), reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	fields, err := s.ListFields(r.Context(), httpx.PathParam(r, "table_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	// total keeps a page from silently hiding fields beyond limit (a table may
	// hold up to 200 of them).
	return httpx.Result{Status: http.StatusOK, Body: pagination.NewOffsetPage(pageOf(fields, p), len(fields))}, nil
}

func (s *Service) handleCreateField(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in FieldInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	field, err := s.CreateField(r.Context(), httpx.PathParam(r, "table_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: field}, nil
}

func (s *Service) handleUpdateField(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var patch FieldPatch
	if err := httpx.Decode(w, r, &patch); err != nil {
		return httpx.Result{}, err
	}
	field, err := s.UpdateField(r.Context(), httpx.PathParam(r, "table_id"), httpx.PathParam(r, "field_id"), patch)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: field}, nil
}

func (s *Service) handleDeleteField(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if err := s.DeleteField(r.Context(), httpx.PathParam(r, "table_id"), httpx.PathParam(r, "field_id")); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleRestoreField(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	field, err := s.RestoreField(r.Context(), httpx.PathParam(r, "table_id"), httpx.PathParam(r, "field_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: field}, nil
}

func (s *Service) handleReorderFields(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in ReorderInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	fields, err := s.ReorderFields(r.Context(), httpx.PathParam(r, "table_id"), in.FieldIDs)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: fields}, nil
}
