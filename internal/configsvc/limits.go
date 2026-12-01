package configsvc

import (
	"context"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
)

// Usage is the current resource consumption of one tenant. Field counts are
// deliberately absent: they are exposed by the table detail endpoint.
type Usage struct {
	Apps              int64 `json:"apps"`
	Tables            int64 `json:"tables"`
	Records           int64 `json:"records"`
	CollabConnections int64 `json:"collab_connections"`
}

// UsageProvider is injected by the slices that own the counters (apps/tables
// in 06, records in 07, collaboration in 10).
type UsageProvider interface {
	Usage(ctx context.Context, tenantID string) (Usage, error)
}

// PageLimitProvider resolves the page-size seam of a slice for the pagination
// entry points. A slice composed without a configuration service passes nil;
// the pagination resolver then keeps the protocol cap as the effective page
// size. Every slice that pages resolves its provider here, so the nil case is
// written once (spec §6, record history and the view read share it).
func PageLimitProvider(svc *Service) pagination.LimitProvider {
	if svc == nil {
		return nil
	}
	return svc.Limits()
}

// Limits evaluates the limit.* configuration keys. Every limit is read from
// the same snapshot as configuration; there is no second store.
type Limits struct {
	svc   *Service
	usage UsageProvider
}

// LimitKind maps one limit onto its effective key, error code and status.
type LimitKind struct {
	Key    string
	Code   string
	Status int
}

// Resource-shaped limits: exceeding them is a conflict.
var (
	KindApps    = LimitKind{Key: KeyAppCount, Code: "limit.app_count_exceeded", Status: http.StatusConflict}
	KindTables  = LimitKind{Key: KeyTableCount, Code: "limit.table_count_exceeded", Status: http.StatusConflict}
	KindFields  = LimitKind{Key: KeyFieldCount, Code: "limit.field_count_exceeded", Status: http.StatusConflict}
	KindRecords = LimitKind{Key: KeyRecordCount, Code: "limit.record_count_exceeded", Status: http.StatusConflict}
	KindViews   = LimitKind{Key: KeyViewCount, Code: "limit.view_count_exceeded", Status: http.StatusConflict}
)

// Request-shaped limits: exceeding them is a validation failure.
var (
	KindBatch        = LimitKind{Key: KeyBatchSize, Code: "limit.batch_size_exceeded", Status: http.StatusUnprocessableEntity}
	KindPage         = LimitKind{Key: KeyPageSize, Code: "limit.page_size_exceeded", Status: http.StatusUnprocessableEntity}
	KindMessageBytes = LimitKind{Key: KeyMessageBytes, Code: "limit.message_bytes_exceeded", Status: http.StatusUnprocessableEntity}
)

// Limit returns the effective value of one limit key for a tenant.
func (l *Limits) Limit(tenantID, key string) int64 {
	return l.svc.Snapshot(tenantID).Int(key)
}

// Ceiling returns the effective global value of one limit key. It is the upper
// bound of a tenant override: a tenant may only lower a limit, never raise it
// above the platform value (FEATURES §6.1, F-PLT-004). A tenant write above it
// is rejected instead of being stored; the read side then resolves a stored
// override that a later lowering overtook to this same value, so
// GET /v1/admin/limits and the enforcement path cannot disagree (ticket 16, D9).
func (l *Limits) Ceiling(key string) int64 {
	return l.svc.Snapshot("").Int(key)
}

// BatchSize is the largest accepted single write batch.
func (l *Limits) BatchSize(tenantID string) int { return int(l.Limit(tenantID, KeyBatchSize)) }

// MessageBytes is the largest accepted collaboration message.
func (l *Limits) MessageBytes(tenantID string) int { return int(l.Limit(tenantID, KeyMessageBytes)) }

// TextLength is the largest accepted single field text.
func (l *Limits) TextLength(tenantID string) int { return int(l.Limit(tenantID, KeyTextLength)) }

// OptionCount is the largest accepted option list.
func (l *Limits) OptionCount(tenantID string) int { return int(l.Limit(tenantID, KeyOptionCount)) }

// Connections is the largest number of concurrent collaboration connections.
func (l *Limits) Connections(tenantID string) int {
	return int(l.Limit(tenantID, KeyCollabConnections))
}

// RateTenant is the tenant-wide request rate in requests per second.
func (l *Limits) RateTenant(tenantID string) int { return int(l.Limit(tenantID, KeyRateTenant)) }

// RateUser is the per-user request rate in requests per second.
func (l *Limits) RateUser(tenantID string) int { return int(l.Limit(tenantID, KeyRateUser)) }

// PageLimit implements pagination.LimitProvider. The protocol maximum is
// still enforced by the pagination package.
func (l *Limits) PageLimit(tenantID string) int {
	value := int(l.Limit(tenantID, KeyPageSize))
	if value <= 0 || value > pagination.ProtocolMax {
		return pagination.ProtocolMax
	}
	return value
}

// Check enforces a limit: current is the usage observed before the operation
// (resource limits) or the requested size (request-shaped limits).
func (l *Limits) Check(tenantID string, kind LimitKind, current int64) error {
	limit := l.Limit(tenantID, kind.Key)
	if current <= limit {
		return nil
	}
	e := errs.New(kind.Code, kind.Status, kind.Code+" limit exceeded")
	e.Details = map[string]any{"resource": kind.Key, "current": current, "limit": limit}
	return e
}

// CheckAdd enforces a count limit for an operation that adds n resources to
// current usage. The check is inclusive: reaching the limit is allowed,
// exceeding it is not.
func (l *Limits) CheckAdd(tenantID string, kind LimitKind, current, n int64) error {
	return l.Check(tenantID, kind, current+n)
}

// CheckConnections rejects a new collaboration connection beyond the tenant
// cap. Connection exhaustion is transient, so it maps to 429 like a rate.
func (l *Limits) CheckConnections(tenantID string, current int64) error {
	limit := l.Limit(tenantID, KeyCollabConnections)
	if current < limit {
		return nil
	}
	e := errs.New("limit.rate_exceeded", http.StatusTooManyRequests, "collaboration connection limit exceeded")
	e.Details = map[string]any{"bucket": "tenant_connections", "resource": KeyCollabConnections, "current": current, "limit": limit}
	return e
}

// Usage reports current consumption through the injected provider.
func (l *Limits) Usage(ctx context.Context, tenantID string) (Usage, error) {
	if l.usage == nil {
		return Usage{}, nil
	}
	return l.usage.Usage(ctx, tenantID)
}
