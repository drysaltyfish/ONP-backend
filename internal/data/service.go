package data

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/fieldtype"
	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/idempotency"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Deps is the composition input of the data-model service.
type Deps struct {
	Pool *pgxpool.Pool
	// Clock and IDs are injectable so tests can replay time and identifiers.
	Clock clock.Clock
	IDs   idgen.Generator
	// Audit receives the structural events inside the business transaction.
	Audit ports.AuditSink
	Log   *slog.Logger
	// Policy is the single authorization layer.
	Policy *policy.Service
	// Config supplies the limits and the app.create_policy switch.
	Config *configsvc.Service
	// Hooks are the seams later slices use (default view, link field).
	Hooks Hooks
	// Registry is the field type registry; it defaults to fieldtype.Default.
	Registry *fieldtype.Registry
}

// Service is the data-model management service.
type Service struct {
	pool     *pgxpool.Pool
	clock    clock.Clock
	ids      idgen.Generator
	audit    ports.AuditSink
	log      *slog.Logger
	policy   *policy.Service
	config   *configsvc.Service
	hooks    Hooks
	registry *fieldtype.Registry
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
	registry := d.Registry
	if registry == nil {
		registry = fieldtype.Default()
	}
	return &Service{
		pool: d.Pool, clock: clk, ids: ids, audit: audit, log: log,
		policy: d.Policy, config: d.Config, hooks: d.Hooks, registry: registry,
	}
}

// SetHooks installs the late-bound seams (default views, link validation).
// It is called once during composition before serving.
func (s *Service) SetHooks(h Hooks) { s.hooks = h }

// Registry exposes the field type registry the service normalizes values
// with; ticket 07 reads it to validate record writes.
func (s *Service) Registry() *fieldtype.Registry { return s.registry }

// --- authorization ---

func (s *Service) subject(ctx context.Context) (policy.Subject, error) {
	if s.policy == nil {
		return policy.Subject{}, errs.Internal(errors.New("data: policy service is not configured"))
	}
	return s.policy.SubjectFrom(ctx)
}

func appResource(app App) policy.Resource {
	return policy.Resource{Type: policy.ResourceApp, ID: app.ID, TenantID: app.TenantID, AppID: app.ID}
}

func tableResource(table Table) policy.Resource {
	return policy.Resource{
		Type: policy.ResourceTable, ID: table.ID, TenantID: table.TenantID,
		AppID: table.AppID, TableID: table.ID,
	}
}

func (s *Service) authorize(ctx context.Context, res policy.Resource, perm policy.Permission) (policy.Subject, error) {
	if s.policy == nil {
		return policy.Subject{}, errs.Internal(errors.New("data: policy service is not configured"))
	}
	return s.policy.Authorize(ctx, res, perm)
}

// authorizeAny allows the operation when any of the permissions is granted,
// which is how the ticket expresses "table:create or table:manage".
func (s *Service) authorizeAny(ctx context.Context, res policy.Resource, perms ...policy.Permission) (policy.Subject, error) {
	if s.policy == nil {
		return policy.Subject{}, errs.Internal(errors.New("data: policy service is not configured"))
	}
	sub, err := s.policy.SubjectFrom(ctx)
	if err != nil {
		return policy.Subject{}, err
	}
	var denial policy.Decision
	for _, perm := range perms {
		decision, err := s.policy.Decide(ctx, sub, res, perm)
		if err != nil {
			return policy.Subject{}, err
		}
		if decision.Allowed {
			return sub, nil
		}
		if denial.Code == "" {
			denial = decision
		}
	}
	return policy.Subject{}, policy.ErrorFor(denial)
}

// --- validation helpers ---

func normalizeName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errValidation("name is required", []map[string]any{fieldDiagnostic("name", "name is required")})
	}
	if utf8.RuneCountInString(name) > MaxNameLength {
		return "", errValidation("name is too long", []map[string]any{
			fieldDiagnostic("name", "name must be at most 100 characters"),
		})
	}
	return name, nil
}

func normalizeDescription(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if utf8.RuneCountInString(trimmed) > MaxDescriptionLength {
		return nil, errValidation("description is too long", []map[string]any{
			fieldDiagnostic("description", "description must be at most 1000 characters"),
		})
	}
	if trimmed == "" {
		return nil, nil
	}
	return &trimmed, nil
}

// --- auditing ---

// auditEvent appends the structural audit row inside the caller's transaction.
// A rejected audit write aborts the business transaction, so a committed
// schema change always has its audit row (ticket 05 rule).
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
		ev.At = s.clock.Now()
	}
	if err := s.audit.Record(ctx, tx, ev); err != nil {
		s.log.ErrorContext(ctx, "audit sink rejected event", "action", ev.Action, "error", err)
		return errs.Internal(err)
	}
	return nil
}

// completeIdempotency stores the response snapshot inside the caller's
// transaction, so a crash after commit cannot re-run the creation.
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

// --- limits ---

func (s *Service) limits() *configsvc.Limits {
	if s.config == nil {
		return nil
	}
	return s.config.Limits()
}

func (s *Service) limit(tenantID, key string) int64 {
	if s.config == nil {
		return 0
	}
	return s.config.Limits().Limit(tenantID, key)
}

func (s *Service) optionLimit(tenantID string) int {
	value := int(s.limit(tenantID, configsvc.KeyOptionCount))
	if value <= 0 || value > fieldtype.MaxOptions {
		return fieldtype.MaxOptions
	}
	return value
}

// now returns the injected clock time in UTC.
func (s *Service) now() time.Time { return s.clock.Now().UTC() }

// restoreDeadline is the last instant a soft-deleted resource can be restored.
func (s *Service) restoreDeadline() time.Time { return s.now().Add(-RestoreWindow) }
