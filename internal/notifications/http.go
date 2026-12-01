package notifications

import (
	"net/http"
	"strconv"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Routes describes the notification endpoints. Every path is relative to the
// version prefix; the inbox is always the caller's own, so no path parameter
// names a user.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/notifications", httpx.Endpoint(s.handleList)),
		httpx.Post("/notifications:read", httpx.Endpoint(s.handleRead)),
	}
}

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	params, err := pagination.Offset(r, configsvc.PageLimitProvider(s.config), reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	unreadOnly, err := unreadOnlyParam(r)
	if err != nil {
		return httpx.Result{}, err
	}
	page, err := s.List(r.Context(), unreadOnly, params.Form())
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: page}, nil
}

func (s *Service) handleRead(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in ReadInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	if err := s.MarkRead(r.Context(), in.IDs); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

// unreadOnlyParam reads the unread_only filter. Only an absent or explicit
// boolean value is accepted: a typo must not silently serve the whole inbox.
func unreadOnlyParam(r *http.Request) (bool, error) {
	raw := r.URL.Query().Get("unread_only")
	if raw == "" {
		return false, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		reason := "unread_only must be a boolean"
		e := errs.Invalid(reason)
		e.Details = map[string]any{"fields": []map[string]any{errs.FieldError("unread_only", reason)}}
		return false, e
	}
	return value, nil
}
