package audit

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Administrator scopes mirrored from the identity slice. The audit package
// deliberately does not import identity: management access is decided only
// by scope, exactly like every other admin surface.
const (
	scopePlatformAdmin = "platform_admin"
	scopeTenantAdmin   = "tenant_admin"
)

type adminCaller struct {
	UserID   string
	TenantID string
	Platform bool
}

func adminCallerFrom(ctx context.Context) (adminCaller, error) {
	var platform, tenantAdmin bool
	for _, scope := range reqctx.Scopes(ctx) {
		switch scope {
		case scopePlatformAdmin:
			platform = true
		case scopeTenantAdmin:
			tenantAdmin = true
		}
	}
	if !platform && !tenantAdmin {
		return adminCaller{}, errs.Forbidden("scope.insufficient", "administrator scope required")
	}
	return adminCaller{
		UserID: reqctx.UserID(ctx), TenantID: reqctx.TenantID(ctx), Platform: platform,
	}, nil
}

func (s *Service) handleListAudit(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	caller, err := adminCallerFrom(r.Context())
	if err != nil {
		return httpx.Result{}, err
	}
	filter, err := auditFilterFrom(r, caller)
	if err != nil {
		return httpx.Result{}, err
	}
	params, err := pageParams(r, caller.TenantID)
	if err != nil {
		return httpx.Result{}, err
	}
	page, err := s.ListAudit(r.Context(), filter, params)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: page}, nil
}

// handleExportAudit streams a CSV attachment and therefore stays a bare
// http.HandlerFunc (it is on the non-JSON whitelist, see
// docs/agents/http-layer.md); errors still go through the single writer.
func (s *Service) handleExportAudit(w http.ResponseWriter, r *http.Request) {
	caller, err := adminCallerFrom(r.Context())
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	filter, err := auditFilterFrom(r, caller)
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	file, err := s.prepareAuditExport(r.Context(), filter, exportActor{
		UserID: caller.UserID, TenantID: caller.TenantID,
		RequestID: reqctx.RequestID(r.Context()),
	})
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="audit-%s.csv"`,
		s.clock.Now().UTC().Format("20060102T150405Z")))
	w.Header().Set("X-Export-Rows", fmt.Sprint(file.Rows))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file.Reader())
}

func (s *Service) handleListAlerts(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	caller, err := adminCallerFrom(r.Context())
	if err != nil {
		return httpx.Result{}, err
	}
	filter, err := alertFilterFrom(r, caller)
	if err != nil {
		return httpx.Result{}, err
	}
	params, err := pageParams(r, caller.TenantID)
	if err != nil {
		return httpx.Result{}, err
	}
	page, err := s.ListAlerts(r.Context(), filter, params)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: page}, nil
}

func (s *Service) handleAckAlert(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	caller, err := adminCallerFrom(r.Context())
	if err != nil {
		return httpx.Result{}, err
	}
	id := httpx.PathParam(r, "alert_id")
	if id == "" {
		return httpx.Result{}, errs.NotFound("alert")
	}
	if err := s.AckAlert(r.Context(), id, AckActor{
		UserID: caller.UserID, TenantID: caller.TenantID, Platform: caller.Platform,
	}); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func auditFilterFrom(r *http.Request, caller adminCaller) (Filter, error) {
	q := r.URL.Query()
	tenant, err := scopedTenant(q.Get("tenant_id"), caller)
	if err != nil {
		return Filter{}, err
	}
	filter := Filter{
		TenantID: tenant, ActorID: q.Get("actor_id"),
		ResourceType: q.Get("resource_type"), Action: q.Get("action"),
	}
	if filter.From, err = parseTimeParam(q.Get("from"), "from"); err != nil {
		return Filter{}, err
	}
	if filter.To, err = parseTimeParam(q.Get("to"), "to"); err != nil {
		return Filter{}, err
	}
	return filter, validateRange(filter.From, filter.To)
}

func alertFilterFrom(r *http.Request, caller adminCaller) (AlertFilter, error) {
	q := r.URL.Query()
	tenant, err := scopedTenant(q.Get("tenant_id"), caller)
	if err != nil {
		return AlertFilter{}, err
	}
	filter := AlertFilter{TenantID: tenant, Level: q.Get("level"), Source: q.Get("source")}
	switch strings.ToLower(q.Get("acknowledged")) {
	case "":
	case "true":
		value := true
		filter.Acknowledged = &value
	case "false":
		value := false
		filter.Acknowledged = &value
	default:
		return AlertFilter{}, fieldError("acknowledged", "must be true or false")
	}
	if filter.Level != "" && filter.Level != "warning" && filter.Level != "error" && filter.Level != "critical" {
		return AlertFilter{}, fieldError("level", "must be warning, error or critical")
	}
	if filter.From, err = parseTimeParam(q.Get("from"), "from"); err != nil {
		return AlertFilter{}, err
	}
	if filter.To, err = parseTimeParam(q.Get("to"), "to"); err != nil {
		return AlertFilter{}, err
	}
	return filter, validateRange(filter.From, filter.To)
}

func scopedTenant(requested string, caller adminCaller) (string, error) {
	if caller.Platform {
		return requested, nil
	}
	if requested != "" && requested != caller.TenantID {
		return "", errs.Forbidden("scope.insufficient", "tenant administrator may only read its own tenant")
	}
	return caller.TenantID, nil
}

// pageParams resolves the paging form of an audit or alert list. Both lists
// serve offset and cursor paging, so the request picks one of the two entry
// points; asking for both at once stays the validation failure clients know.
func pageParams(r *http.Request, tenantID string) (PageParams, error) {
	q := r.URL.Query()
	if q.Has("offset") && q.Has("cursor") {
		return PageParams{}, errs.Invalid("offset and cursor are mutually exclusive")
	}
	if q.Has("cursor") {
		keyset, err := pagination.Keyset(r, nil, tenantID)
		if err != nil {
			return PageParams{}, err
		}
		return PageParams{Limit: keyset.Limit, Cursor: keyset.Cursor}, nil
	}
	offsetPage, err := pagination.Offset(r, nil, tenantID)
	if err != nil {
		return PageParams{}, err
	}
	params := PageParams{Limit: offsetPage.Limit}
	if q.Get("offset") != "" {
		params.Offset = &offsetPage.Offset
	}
	return params, nil
}

func parseTimeParam(value, field string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fieldError(field, "must be an RFC 3339 timestamp")
}

func validateRange(from, to time.Time) error {
	if !from.IsZero() && !to.IsZero() && from.After(to) {
		return fieldError("from", "must not be after to")
	}
	return nil
}

func fieldError(field, reason string) error {
	return errs.WithDetails(errs.Invalid(reason), map[string]any{
		"fields": []map[string]any{errs.FieldError(field, reason)},
	})
}
