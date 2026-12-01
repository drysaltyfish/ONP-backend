package search

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
)

// Routes describes the administrative search endpoint. The record search itself
// lives in the record read slice (internal/query), which owns the projection,
// the field trimming and the row predicate.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Post("/admin/search:reindex", httpx.Endpoint(s.handleReindex)),
	}
}

// reindexBody is the request body of search:reindex. A platform administrator
// has no tenant of its own, so it names the tenant to rebuild.
type reindexBody struct {
	TenantID string `json:"tenant_id"`
}

// handleReindex queues one full rebuild of a tenant index and answers 202 with
// the job. Submitting twice while a rebuild is pending returns the same job, so
// the endpoint is idempotent (spec D7.3: 重建幂等可重入).
func (s *Service) handleReindex(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if !hasScope(r.Context(), scopePlatformAdmin) {
		return httpx.Result{}, errs.Forbidden("scope.insufficient", "platform administrator scope required")
	}
	// The rebuild names its tenant in the body, so an absent body is a
	// malformed request: Decode, not the optional-body entry the http-layer
	// convention keeps for endpoints whose body really is optional.
	var body reindexBody
	if err := httpx.Decode(w, r, &body); err != nil {
		return httpx.Result{}, err
	}
	tenantID := strings.TrimSpace(body.TenantID)
	if tenantID == "" {
		tenantID = reqctx.TenantID(r.Context())
	}
	if tenantID == "" {
		e := errs.Invalid("tenant_id is required")
		e.Details = map[string]any{"fields": []map[string]any{
			errs.FieldError("tenant_id", "a platform administrator must name the tenant to rebuild"),
		}}
		return httpx.Result{}, e
	}
	// A missing, foreign or suspended tenant is the documented 404; a database
	// failure is classified by the shared single-row helper.
	var found string
	scanErr := s.pool.QueryRow(r.Context(),
		"SELECT id FROM tenants WHERE id=$1 AND status='active'", tenantID).Scan(&found)
	if _, err := db.One("tenant", found, scanErr); err != nil {
		return httpx.Result{}, err
	}
	job, err := s.submitReindex(r.Context(), tenantID, reqctx.UserID(r.Context()), "manual")
	if err != nil {
		s.log.ErrorContext(r.Context(), "search rebuild could not be queued", "tenant_id", tenantID, "error", err)
		if typed, ok := errs.As(err); ok {
			return httpx.Result{}, typed
		}
		return httpx.Result{}, errs.New("internal.error", http.StatusInternalServerError,
			"the rebuild job could not be queued")
	}
	return httpx.Result{Status: http.StatusAccepted, Body: job}, nil
}

// hasScope reports whether the request carries one scope.
func hasScope(ctx context.Context, scope string) bool {
	for _, value := range reqctx.Scopes(ctx) {
		if value == scope {
			return true
		}
	}
	return false
}

// FieldDeleting is the data-model hook that removes the index rows of a field
// definition in the transaction that deletes it. It never names a peer field.
func (s *Service) FieldDeleting(ctx context.Context, tx pgx.Tx, table data.Table, field data.Field) (*data.PeerFieldRef, error) {
	return nil, s.index.DropField(ctx, tx, table.ID, field.ID, "")
}

// FieldRestored is the data-model hook that rebuilds the index rows of a
// restored field from the values the same transaction restored. A restored field
// definition would otherwise stay findable only after a full rebuild.
func (s *Service) FieldRestored(ctx context.Context, tx pgx.Tx, table data.Table, field data.Field) error {
	return s.index.IndexField(ctx, tx, table.ID, field, time.Time{})
}

// FieldDeletingHook is the signature of data.Hooks.FieldDeleting.
type FieldDeletingHook func(ctx context.Context, tx pgx.Tx, table data.Table, field data.Field) (*data.PeerFieldRef, error)

// FieldRestoredHook is the signature of data.Hooks.FieldRestored.
type FieldRestoredHook func(ctx context.Context, tx pgx.Tx, table data.Table, field data.Field) error

// ChainFieldDeleting composes the search cleanup after the hooks already
// installed (the relation mirror of ticket 02): a composition that installs one
// hook must not silently replace another. A nil element is skipped.
func ChainFieldDeleting(hooks ...FieldDeletingHook) FieldDeletingHook {
	return func(ctx context.Context, tx pgx.Tx, table data.Table, field data.Field) (*data.PeerFieldRef, error) {
		for _, hook := range hooks {
			if hook == nil {
				continue
			}
			peer, err := hook(ctx, tx, table, field)
			if err != nil {
				return nil, err
			}
			if peer != nil {
				return peer, nil
			}
		}
		return nil, nil
	}
}

// ChainFieldRestored composes the search hook after the hooks already installed.
func ChainFieldRestored(hooks ...FieldRestoredHook) FieldRestoredHook {
	return func(ctx context.Context, tx pgx.Tx, table data.Table, field data.Field) error {
		for _, hook := range hooks {
			if hook == nil {
				continue
			}
			if err := hook(ctx, tx, table, field); err != nil {
				return err
			}
		}
		return nil
	}
}
