package records

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
)

// restoreRoutes describes the history restore endpoints. The record-level one
// answers synchronously with the restored record; the table-level one queues a
// job and answers 202, because replaying a whole table is not a request-sized
// amount of work.
func (s *Service) restoreRoutes() []httpx.Route {
	return []httpx.Route{
		httpx.Post("/records/{record_id}/history:restore", httpx.Endpoint(s.handleHistoryRestoreRecord)),
		httpx.Post("/tables/{table_id}/history:restore", httpx.Endpoint(s.handleHistoryRestoreTable)),
	}
}

func (s *Service) handleHistoryRestoreRecord(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in RestoreRequest
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	result, err := s.RecordRestore(r.Context(), httpx.PathParam(r, "record_id"), in.input())
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{
		Status: http.StatusOK,
		Body:   RecordRestoreResponse{Record: result.Record, Warnings: result.Warnings},
	}, nil
}

func (s *Service) handleHistoryRestoreTable(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in RestoreRequest
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	job, err := s.SubmitTableRestore(r.Context(), httpx.PathParam(r, "table_id"), in.input())
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusAccepted, Body: job}, nil
}
