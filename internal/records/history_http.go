package records

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
)

// historyRoutes describes the history read endpoints of the records slice.
func (s *Service) historyRoutes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/records/{record_id}/history", httpx.Endpoint(s.handleRecordHistory)),
	}
}

func (s *Service) handleRecordHistory(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	history, err := s.RecordHistory(r.Context(), httpx.PathParam(r, "record_id"), defaultHistoryLimit)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: history}, nil
}

// defaultHistoryLimit is the record-level history cap: the endpoint reports no
// total, so it returns the newest entries of one record.
const defaultHistoryLimit = 100
