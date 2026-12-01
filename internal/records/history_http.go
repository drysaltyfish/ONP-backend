package records

import (
	"net/http"
	"strconv"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// defaultHistoryLimit is the record-level history cap: the endpoint reports no
// total, so it answers with the newest entries of one record.
const defaultHistoryLimit = 100

// historyRoutes describes the history read endpoints of the records slice.
func (s *Service) historyRoutes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/records/{record_id}/history", httpx.Endpoint(s.handleRecordHistory)),
		httpx.Get("/tables/{table_id}/history", httpx.Endpoint(s.handleTableHistory)),
	}
}

func (s *Service) handleRecordHistory(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	query, err := recordHistoryQuery(r)
	if err != nil {
		return httpx.Result{}, err
	}
	history, err := s.RecordHistory(r.Context(), httpx.PathParam(r, "record_id"), query)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: history}, nil
}

func (s *Service) handleTableHistory(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	query, err := s.tableHistoryQuery(r)
	if err != nil {
		return httpx.Result{}, err
	}
	history, err := s.TableHistory(r.Context(), httpx.PathParam(r, "table_id"), query)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: history}, nil
}

// recordHistoryQuery reads the record-level history parameters. The endpoint
// reports no page, so it takes a bounded number of entries and no offset.
func recordHistoryQuery(r *http.Request) (HistoryQuery, error) {
	query := HistoryQuery{}
	if err := readHistoryFilters(r, &query); err != nil {
		return HistoryQuery{}, err
	}
	limit, err := historyLimit(r)
	if err != nil {
		return HistoryQuery{}, err
	}
	query.Limit = limit
	return query, nil
}

// tableHistoryQuery reads the table-level history parameters, including the
// offset page the resource declares.
func (s *Service) tableHistoryQuery(r *http.Request) (HistoryQuery, error) {
	page, err := pagination.Offset(r, s.limits(), reqctx.TenantID(r.Context()))
	if err != nil {
		return HistoryQuery{}, err
	}
	query := HistoryQuery{Limit: page.Limit, Offset: page.Offset}
	if err := readHistoryFilters(r, &query); err != nil {
		return HistoryQuery{}, err
	}
	query.RecordID = r.URL.Query().Get("record_id")
	return query, nil
}

// readHistoryFilters reads the filters both history endpoints share.
func readHistoryFilters(r *http.Request, query *HistoryQuery) error {
	values := r.URL.Query()
	if raw := values.Get("from"); raw != "" {
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return errHistoryParam("from", "from must be an RFC 3339 timestamp")
		}
		query.From = at
	}
	if raw := values.Get("to"); raw != "" {
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return errHistoryParam("to", "to must be an RFC 3339 timestamp")
		}
		query.To = &at
	}
	query.ActorID = values.Get("actor_id")
	return nil
}

// historyLimit resolves the record-level entry cap.
func historyLimit(r *http.Request) (int, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return defaultHistoryLimit, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 {
		return 0, errHistoryParam("limit", "limit must be a positive integer")
	}
	if limit > pagination.ProtocolMax {
		return 0, errHistoryLimit(limit)
	}
	return limit, nil
}

// errHistoryParam rejects one malformed history parameter.
func errHistoryParam(field, reason string) *errs.Error {
	e := errs.Invalid(reason)
	e.Details = map[string]any{"fields": []map[string]any{errs.FieldError(field, reason)}}
	return e
}

// errHistoryLimit reports a record-level limit above the protocol page cap.
func errHistoryLimit(current int) *errs.Error {
	e := errs.New("limit.page_size_exceeded", http.StatusUnprocessableEntity, "limit exceeds the effective page size")
	e.Details = map[string]any{"resource": "limit.page_size", "current": current, "limit": pagination.ProtocolMax}
	return e
}
