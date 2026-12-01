package records

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/policy"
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
	// Registry is the field type registry. It is required: the write path
	// normalizes values and the predicate engine compares them with the same
	// declarations, so there is no process-wide fallback (ticket 06).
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
	auditor   ports.Auditor
	alert     ports.AlertSink
	log       *slog.Logger
	policy    *policy.Service
	config    *configsvc.Service
	tables    TableStore
	registry  *fieldtype.Registry
	publisher Publisher
	// fieldValues is the late-bound database-backed value validator.
	fieldValues FieldValueValidator
	// relations is the late-bound relation maintenance of the edge-table field
	// types (ticket 02).
	relations RelationMaintainer
	// jobs is the asynchronous task seam of the table-level restore (ticket 08).
	jobs JobService
	// search is the derived full-table search index of ticket 17. The zero value
	// keeps the index untouched.
	search SearchIndex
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
	clk := clock.Or(d.Clock)
	ids := idgen.Or(d.IDs)
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	auditor := ports.NewAuditor(ports.AuditOr(d.Audit, log), clk, log)
	alert := d.Alert
	if alert == nil {
		alert = ports.LogAlert{Log: log}
	}
	registry := fieldtype.Require(d.Registry)
	publisher := d.Publisher
	if publisher == nil {
		publisher = NopPublisher{}
	}
	return &Service{
		pool: d.Pool, clock: clk, ids: ids, auditor: auditor, alert: alert, log: log,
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
