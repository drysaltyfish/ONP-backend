package configsvc

import (
	"context"
	"encoding/json"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Configuration scopes.
const (
	ScopeGlobal = "global"
	ScopeTenant = "tenant"
)

// Effective value sources.
const (
	SourceDefault        = "default"
	SourceGlobal         = "global"
	SourceTenantOverride = "tenant_override"
)

// EventConfigChanged is published inside the write transaction; instances
// invalidate their cached scopes and rebuild lazily.
const EventConfigChanged = "config.changed"

// Audit actions emitted for configuration writes.
const (
	ActionConfigWrite    = "config.write"
	ActionConfigRollback = "config.rollback"
)

// maxBatchItems bounds one configuration write.
const maxBatchItems = 100

// Entry is one effective configuration item with its provenance.
type Entry struct {
	Key       string     `json:"key"`
	Value     any        `json:"value"`
	Source    string     `json:"source"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// Item is one requested write. The value is decoded as raw JSON so that
// integer bounds survive transport.
type Item struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

// Change is the before/after summary recorded in a version.
type Change struct {
	Key    string `json:"key"`
	Before any    `json:"before"`
	After  any    `json:"after"`
}

// Version is one immutable configuration snapshot.
type Version struct {
	Version   int64     `json:"version"`
	Scope     string    `json:"scope"`
	TenantID  string    `json:"tenant_id,omitempty"`
	ActorID   string    `json:"actor_id"`
	CreatedAt time.Time `json:"created_at"`
	Changes   []Change  `json:"changes"`
}

// Actor is the administrative caller of a configuration operation.
type Actor struct {
	UserID   string
	TenantID string
	Scopes   []string
}

// HasScope reports whether the actor carries a managed scope.
func (a Actor) HasScope(scope string) bool {
	for _, s := range a.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// IsPlatformAdmin reports platform-wide administrative authority.
func (a Actor) IsPlatformAdmin() bool { return a.HasScope("platform_admin") }

// IsTenantAdmin reports tenant-scoped administrative authority.
func (a Actor) IsTenantAdmin() bool { return a.HasScope("tenant_admin") }

// ActorFrom extracts the authenticated caller from the request context.
func ActorFrom(ctx context.Context) Actor {
	return Actor{
		UserID:   reqctx.UserID(ctx),
		TenantID: reqctx.TenantID(ctx),
		Scopes:   reqctx.Scopes(ctx),
	}
}

func errScopeInsufficient() *errs.Error {
	return errs.Forbidden("scope.insufficient", "insufficient scope")
}

func errNotFound(resource string) *errs.Error {
	return errs.NotFound(resource)
}

// invalidValue builds one 422 field diagnostic for a configuration key.
func invalidValue(key, reason string) *errs.Error {
	return errs.Fields("invalid configuration value", []map[string]any{{"field": key, "reason": reason}})
}

// invalidBatch merges per-key diagnostics into one 422 response.
func invalidBatch(fields []map[string]any) *errs.Error {
	return errs.Fields("invalid configuration write", fields)
}
