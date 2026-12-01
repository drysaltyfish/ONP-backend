package records

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TableStore is the narrow seam the record write path needs from the
// data-model slice: locking a table (which also proves the table and its
// application are active and belong to the tenant) and loading field
// definitions. *data.Service implements it.
type TableStore interface {
	LockTable(ctx context.Context, q db.Querier, tenantID, tableID string) (data.Table, error)
	FieldsForTable(ctx context.Context, q db.Querier, tableID string) ([]data.Field, error)
}

// Deps is the composition input of the record service.
type Deps struct {
	Pool  *pgxpool.Pool
	Clock clock.Clock
	IDs   idgen.Generator
	// Audit receives the record audit entry inside the business transaction.
	Audit ports.AuditSink
	// Alert receives the broadcast-failure alert after a committed write.
	Alert ports.AlertSink
	Log   *slog.Logger
	// Policy is the single authorization layer.
	Policy *policy.Service
	// Config supplies the record, batch and text limits.
	Config *configsvc.Service
	// Tables is the data-model slice.
	Tables TableStore
	// Registry is the field type registry; it defaults to fieldtype.Default.
	Registry *fieldtype.Registry
	// Publisher delivers committed operations to ticket 10. The zero value
	// discards events, which is the M1 default until collaboration lands.
	Publisher Publisher
	// FieldValidator validates normalized values against the database (ticket
	// 11 checks link targets). The zero value skips the check.
	FieldValidator FieldValueValidator
}

// Service is the record write service.
type Service struct {
	pool      *pgxpool.Pool
	clock     clock.Clock
	ids       idgen.Generator
	audit     ports.AuditSink
	alert     ports.AlertSink
	log       *slog.Logger
	policy    *policy.Service
	config    *configsvc.Service
	tables    TableStore
	registry  *fieldtype.Registry
	publisher Publisher
	// fieldValues is the late-bound database-backed value validator.
	fieldValues FieldValueValidator
}

// SetPublisher installs the collaboration fan-out after composition. The
// default discards events.
func (s *Service) SetPublisher(p Publisher) {
	if p != nil {
		s.publisher = p
	}
}

// New builds the service with production defaults for anything omitted.
func New(d Deps) *Service {
	clk := d.Clock
	if clk == nil {
		clk = clock.System{}
	}
	ids := d.IDs
	if ids == nil {
		ids = idgen.NewULID()
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	audit := d.Audit
	if audit == nil {
		audit = ports.LogAudit{Log: log}
	}
	alert := d.Alert
	if alert == nil {
		alert = ports.LogAlert{Log: log}
	}
	registry := d.Registry
	if registry == nil {
		registry = fieldtype.Default()
	}
	publisher := d.Publisher
	if publisher == nil {
		publisher = NopPublisher{}
	}
	return &Service{
		pool: d.Pool, clock: clk, ids: ids, audit: audit, alert: alert, log: log,
		policy: d.Policy, config: d.Config, tables: d.Tables,
		registry: registry, publisher: publisher, fieldValues: d.FieldValidator,
	}
}

// Registry exposes the field type registry the write path normalizes with.
func (s *Service) Registry() *fieldtype.Registry { return s.registry }

// --- authorization ---

func (s *Service) subject(ctx context.Context) (policy.Subject, error) {
	if s.policy == nil {
		return policy.Subject{}, errs.Internal(errors.New("records: policy service is not configured"))
	}
	return s.policy.SubjectFrom(ctx)
}

func recordResource(table data.Table) policy.Resource {
	return policy.Resource{
		Type: policy.ResourceRecord, ID: table.ID, TenantID: table.TenantID,
		AppID: table.AppID, TableID: table.ID,
	}
}

// authorize answers one decision for an already resolved subject.
func (s *Service) authorize(ctx context.Context, sub policy.Subject, table data.Table, perm policy.Permission) error {
	if s.policy == nil {
		return errs.Internal(errors.New("records: policy service is not configured"))
	}
	decision, err := s.policy.Decide(ctx, sub, recordResource(table), perm)
	if err != nil {
		return err
	}
	if !decision.Allowed {
		return policy.ErrorFor(decision)
	}
	return nil
}

// --- auditing and idempotency ---

// auditEvent appends the record audit row inside the caller's transaction. A
// rejected audit write aborts the business transaction, so a committed write
// always has its audit entry (ticket 05 rule).
func (s *Service) auditEvent(ctx context.Context, tx pgx.Tx, ev ports.AuditEvent) error {
	if ev.TenantID == "" {
		ev.TenantID = reqctx.TenantID(ctx)
	}
	if ev.ActorID == "" {
		ev.ActorID = reqctx.UserID(ctx)
	}
	if ev.RequestID == "" {
		ev.RequestID = reqctx.RequestID(ctx)
	}
	if ev.At.IsZero() {
		ev.At = s.now()
	}
	if err := s.audit.Record(ctx, tx, ev); err != nil {
		s.log.ErrorContext(ctx, "audit sink rejected event", "action", ev.Action, "error", err)
		return errs.Internal(err)
	}
	return nil
}

// completeIdempotency stores the response snapshot inside the caller's
// transaction, so a crash after commit cannot re-run the write.
func (s *Service) completeIdempotency(ctx context.Context, tx pgx.Tx, status int, payload any) error {
	if reqctx.Idem(ctx) == nil {
		return nil
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return errs.Internal(err)
	}
	if err := idempotency.CompleteInTx(ctx, tx, status, body); err != nil {
		return errs.Internal(err)
	}
	return nil
}

// --- limits and time ---

func (s *Service) limits() *configsvc.Limits {
	if s.config == nil {
		return nil
	}
	return s.config.Limits()
}

// batchLimit is the effective limit.batch_size of the tenant.
func (s *Service) batchLimit(tenantID string) int64 {
	if s.limits() == nil {
		return 1000
	}
	value := s.limits().Limit(tenantID, configsvc.KeyBatchSize)
	if value <= 0 {
		return 1000
	}
	return value
}

// textLimit is the effective limit.text_length of the tenant.
func (s *Service) textLimit(tenantID string) int64 {
	if s.limits() == nil {
		return 0
	}
	return s.limits().Limit(tenantID, configsvc.KeyTextLength)
}

// checkRecordLimit rejects a write that would push the table past
// limit.record_count.
func (s *Service) checkRecordLimit(tenantID string, table data.Table, add int64) error {
	if s.limits() == nil || add <= 0 {
		return nil
	}
	current := table.RecordCount + add
	limit := s.limits().Limit(tenantID, configsvc.KeyRecordCount)
	if current <= limit {
		return nil
	}
	return errRecordLimit(current, limit)
}

// checkBatchSize rejects a batch larger than limit.batch_size.
func (s *Service) checkBatchSize(tenantID string, size int) error {
	limit := s.batchLimit(tenantID)
	if int64(size) <= limit {
		return nil
	}
	return errBatchSize(int64(size), limit)
}

// now returns the injected clock time in UTC.
func (s *Service) now() time.Time { return s.clock.Now().UTC() }

// restoreDeadline is the last instant a soft-deleted record can be restored.
func (s *Service) restoreDeadline() time.Time { return s.now().Add(-RestoreWindow) }

// newID returns one ULID.
func (s *Service) newID() string { return s.ids.New() }
