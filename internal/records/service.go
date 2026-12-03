package records

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/data"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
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

// Deps is the composition input of the record service. Every seam a write path
// depends on is construction input: a missing one fails here, while the graph
// is assembled, instead of becoming a request-time 500 or a silently skipped
// step (ticket 08).
//
// The relation maintenance, the job framework and the search index have no
// dependency cycle (search does not import this package; the maintainer only
// needs the field type registry and an id generator), so they are fields. The
// three seams that do close a cycle — the collaboration fan-out, link's
// database-backed value validator and the query slice's row predicate compiler,
// which all import this package — are bound after construction with
// BindPublisher / BindFieldValidator / BindRowScopeCompiler and verified by
// Ready.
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
	// Relations derives relation cells from the edge table inside the write
	// transaction (ticket 02). It is required: without it a relation value is
	// stored as submitted instead of being derived, which is a silent
	// divergence, not a feature toggle.
	Relations RelationMaintainer
	// Jobs queues the table-level restore as a task (ticket 08). It is required:
	// the endpoint exists, so a graph without a job framework cannot serve.
	Jobs JobService
	// Search maintains the derived full-table index of every write inside the
	// same transaction (ticket 17). It is required for the same reason: a write
	// that skips the index is a search that silently misses it.
	Search SearchIndex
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
	// relations is the relation maintenance of the edge-table field types
	// (ticket 02).
	relations RelationMaintainer
	// jobs is the asynchronous task seam of the table-level restore (ticket 08).
	jobs JobService
	// search is the derived full-table search index of ticket 17.
	search SearchIndex
	// rowScope is the late-bound compiler of a stored row predicate into SQL
	// (ADR-0016). The query slice imports this package, so the seam cannot be
	// constructor input.
	rowScope RowScopeCompiler
}

// ScopeClause is one parameterized SQL fragment over the records table.
//
// It is what a RowScopeCompiler returns: the caller ANDs SQL onto the WHERE
// clause of a statement whose outer relation is named records, and appends Args
// in the same order. Placeholders are numbered from the firstArg the compiler
// was called with, so the fragment can be appended after the caller's own
// arguments without renumbering.
type ScopeClause struct {
	SQL  string
	Args []any
}

// RowScopeCompiler compiles a stored row predicate into SQL. query implements
// it; records holds it as a late-bound seam because query imports records.
//
// The contract of RowScopeClause:
//
//   - The fragment is only ever an AND term; the outer relation must be named
//     records (a lookup fragment correlates on records.id, and its inner data
//     refers to the target-row alias t).
//   - Values travel as parameters only; placeholders start at firstArg and Args
//     is in placeholder order.
//   - A predicate whose Restricts() is false yields an empty fragment (no AND
//     term), exactly like the read path.
//   - A predicate that cannot be evaluated (unknown field, operator not
//     applicable, malformed comparison value) compiles to FALSE, never to an
//     empty fragment and never to a 500: an empty fragment would let every row
//     through, which is the opposite of what the stored boundary means.
type RowScopeCompiler interface {
	RowScopeClause(ctx context.Context, scope ReadScope, firstArg int) (ScopeClause, error)
}

// New builds the service. Every constructor input is required: a composition
// that forgets one fails here, not on the first request that needs it.
func New(d Deps) (*Service, error) {
	if d.Pool == nil {
		return nil, errors.New("records: a database pool is required")
	}
	if d.Tables == nil {
		return nil, errors.New("records: the data-model table store is required")
	}
	if d.Policy == nil {
		return nil, errors.New("records: the policy service is required")
	}
	if d.Registry == nil {
		return nil, errors.New("records: a field type registry is required")
	}
	if d.Relations == nil {
		return nil, errors.New("records: the relation maintainer is required")
	}
	if d.Jobs == nil {
		return nil, errors.New("records: the job service is required")
	}
	if d.Search == nil {
		return nil, errors.New("records: the search index is required")
	}
	clk := clock.Or(d.Clock)
	ids := idgen.Or(d.IDs)
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	auditor := ports.NewAuditor(ports.AuditOr(d.Audit, log), clk, log)
	alert := ports.AlertOr(d.Alert, log)
	return &Service{
		pool: d.Pool, clock: clk, ids: ids, auditor: auditor, alert: alert, log: log,
		policy: d.Policy, config: d.Config, tables: d.Tables, registry: d.Registry,
		relations: d.Relations, jobs: d.Jobs, search: d.Search,
	}, nil
}

// BindPublisher installs the collaboration fan-out. The channel imports this
// package, so the seam cannot be constructor input; Ready refuses a graph that
// serves without it.
func (s *Service) BindPublisher(p Publisher) { s.publisher = p }

// BindFieldValidator installs the database-backed value validator (ticket 11
// checks link targets). The link slice imports this package, so the seam cannot
// be constructor input; Ready refuses a graph that serves without it.
func (s *Service) BindFieldValidator(v FieldValueValidator) { s.fieldValues = v }

// BindRowScopeCompiler installs the compiler of a stored row predicate into SQL
// (ADR-0016). The query slice imports this package, so the seam cannot be
// constructor input; Ready refuses a graph that serves without it, because the
// table-level restore would otherwise read every row of the table instead of the
// rows the caller's authorization scopes in.
func (s *Service) BindRowScopeCompiler(c RowScopeCompiler) { s.rowScope = c }

// Ready reports the composition facts New cannot check for itself: the three
// cycle-bound seams. The composition root calls it once before the graph
// serves, so a forgotten binding is a start-up failure instead of a write that
// quietly stops broadcasting, stops validating link targets or a table restore
// that reads rows the caller's row predicate hides.
func (s *Service) Ready() error {
	var missing []string
	if s.publisher == nil {
		missing = append(missing, "publisher")
	}
	if s.fieldValues == nil {
		missing = append(missing, "field value validator")
	}
	if s.rowScope == nil {
		missing = append(missing, "row scope compiler")
	}
	if len(missing) == 0 {
		return nil
	}
	return errors.New("records: not ready: missing " + strings.Join(missing, ", "))
}

// Registry exposes the field type registry the write path normalizes with.
func (s *Service) Registry() *fieldtype.Registry { return s.registry }

// --- authorization ---

func (s *Service) subject(ctx context.Context) (policy.Subject, error) {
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
