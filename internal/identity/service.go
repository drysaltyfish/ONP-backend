package identity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/idgen"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/platform/server"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// LockWindow is the sliding window in which repeated failures count.
	LockWindow = 15 * time.Minute
	// LockDuration is how long an account stays locked after the last failure.
	LockDuration = 15 * time.Minute
	// MaxFailures is the number of consecutive failures that triggers a lock.
	MaxFailures = 5
	// CacheTTL is the authentication-state reconciliation interval.
	CacheTTL = 5 * time.Second
)

// Deps is the identity service composition input.
type Deps struct {
	Pool     *pgxpool.Pool
	Clock    clock.Clock
	IDs      idgen.Generator
	Signer   *Signer
	Hasher   *PasswordHasher
	Audit    ports.AuditSink
	Log      *slog.Logger
	CacheTTL time.Duration
	// Apps optionally fills /auth/me with accessible applications. The data
	// slice installs it after composition; nil keeps the M1 placeholder.
	Apps AppLister
	// GroupGuard rejects deleting a group that is still referenced by a role
	// binding. The policy slice supplies it at composition.
	GroupGuard func(ctx context.Context, tenantID, groupID string) error
	// Limits maps tenant limit overrides onto the configuration slice. Nil
	// keeps the pre-configuration placeholder error.
	Limits LimitsWriter
	// PageLimits resolves the tenant page cap of the list endpoints. Nil keeps
	// the protocol maximum, which is what a single-slice composition gets.
	PageLimits pagination.LimitProvider
}

// LimitsWriter applies tenant limit overrides through the config slice.
type LimitsWriter interface {
	SetTenantLimits(ctx context.Context, actor Actor, tenantID string, limits map[string]int) error
}

// AppLister lists applications visible to a user.
type AppLister interface {
	AppsForUser(ctx context.Context, tenantID, userID string) ([]any, error)
}

// Service implements tenants, users, groups, local authentication and the
// current-identity endpoint.
type Service struct {
	pool       *pgxpool.Pool
	store      *Store
	clock      clock.Clock
	ids        idgen.Generator
	signer     *Signer
	hasher     *PasswordHasher
	auditor    ports.Auditor
	log        *slog.Logger
	cache      *SessionCache
	auth       *Authenticator
	apps       AppLister
	groupGuard func(ctx context.Context, tenantID, groupID string) error
	limits     LimitsWriter
	pageLimits pagination.LimitProvider
}

// New builds the service.
//
// A missing Signer is a composition error, not a request-time one: the signing
// key is the one dependency with no usable fallback (clock.Or and idgen.Or
// cover the other two), so the constructor fails fast while the graph is
// assembled instead of storing a nil that Authenticate dereferences on the
// first authenticated request. Deps is programmer input, so this is a panic
// rather than an error path the request layer would have to classify.
func New(d Deps) *Service {
	if d.Signer == nil {
		panic("identity.New: Signer is required")
	}
	clk := clock.Or(d.Clock)
	ids := idgen.Or(d.IDs)
	hasher := d.Hasher
	if hasher == nil {
		hasher = DefaultPasswordHasher()
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	auditor := ports.NewAuditor(ports.AuditOr(d.Audit, log), clk, log)
	ttl := d.CacheTTL
	if ttl <= 0 {
		ttl = CacheTTL
	}
	store := NewStore(d.Pool)
	cache := NewSessionCache(ttl, func() time.Time { return clk.Now() })
	d.Signer.SetClock(func() time.Time { return clk.Now() })
	return &Service{
		pool: d.Pool, store: store, clock: clk, ids: ids, signer: d.Signer,
		hasher: hasher, auditor: auditor, log: log, cache: cache, apps: d.Apps,
		auth:       &Authenticator{signer: d.Signer, store: store, pool: d.Pool, cache: cache, clock: clk},
		groupGuard: d.GroupGuard,
		limits:     d.Limits,
		pageLimits: d.PageLimits,
	}
}

// Signer exposes the access token signer for tests and composition.
func (s *Service) Signer() *Signer { return s.signer }

// Hasher exposes the password hasher for composition and tests.
func (s *Service) Hasher() *PasswordHasher { return s.hasher }

// Cache exposes the session cache so the event bus can invalidate it.
func (s *Service) Cache() *SessionCache { return s.cache }

// Authenticator returns the bearer token validator used by the HTTP server.
func (s *Service) Authenticator() server.Authenticator { return s.auth }

// OnEvent invalidates cached authentication state when a peer instance
// publishes a change.
func (s *Service) OnEvent(_ context.Context, ev ports.Event) {
	if len(ev.Subjects) > 0 {
		for _, sub := range ev.Subjects {
			s.cache.InvalidateUser(sub.ID)
		}
		return
	}
	if ev.TenantID != "" {
		s.cache.InvalidateTenant(ev.TenantID)
	}
}

// ActorFrom resolves the caller from request context.
func (s *Service) ActorFrom(ctx context.Context) (Actor, error) {
	userID := reqctx.UserID(ctx)
	if userID == "" {
		return Actor{}, errTokenMissing()
	}
	entry, err := s.authenticatorSnapshot(ctx, userID)
	if err != nil {
		return Actor{}, err
	}
	if entry.Missing || entry.Status != UserActive {
		return Actor{}, errTokenInvalid()
	}
	if entry.TenantStatus == TenantSuspended {
		return Actor{}, errTenantSuspended()
	}
	return Actor{UserID: entry.UserID, TenantID: derefString(entry.TenantID), Scopes: nonNilStrings(entry.Scopes)}, nil
}

func (s *Service) authenticatorSnapshot(ctx context.Context, userID string) (sessionEntry, error) {
	if e, ok := s.cache.get(userID); ok {
		return e, nil
	}
	e, err := s.auth.load(ctx, userID)
	if err != nil {
		return sessionEntry{}, err
	}
	s.cache.put(e)
	return e, nil
}

func (s *Service) requireTenantAdmin(actor Actor) error {
	if actor.TenantID == "" || !actor.IsTenantAdmin() {
		return errScopeInsufficient()
	}
	return nil
}

// Bootstrap creates the platform administrator from the environment when none
// exists. An existing account is never overwritten; a conflicting username or
// email fails startup instead.
func (s *Service) Bootstrap(ctx context.Context, username, email, password string) (BootstrapResult, error) {
	n, err := s.store.CountPlatformAdmins(ctx, s.pool)
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("count platform administrators: %w", err)
	}
	if n > 0 {
		s.log.InfoContext(ctx, "platform administrator already present; bootstrap skipped")
		return BootstrapResult{}, nil
	}
	if err := ValidateUsername(username); err != nil {
		return BootstrapResult{}, fmt.Errorf("bootstrap administrator username: %w", err)
	}
	if err := ValidatePassword(password); err != nil {
		return BootstrapResult{}, fmt.Errorf("bootstrap administrator password: %w", err)
	}
	normalizedEmail := NormalizeEmail(email)
	if normalizedEmail != "" {
		if err := ValidateEmail(normalizedEmail); err != nil {
			return BootstrapResult{}, fmt.Errorf("bootstrap administrator email: %w", err)
		}
	}
	name, mail := NormalizeUsername(username), normalizedEmail
	nameTaken, emailTaken, err := s.store.IdentityTaken(ctx, s.pool, name, mail)
	if err != nil {
		return BootstrapResult{}, err
	}
	if nameTaken || emailTaken {
		return BootstrapResult{}, errors.New("bootstrap administrator: username or email already exists")
	}
	hash, err := s.hasher.Hash(password)
	if err != nil {
		return BootstrapResult{}, err
	}
	now := s.clock.Now()
	u := User{
		ID: s.ids.New(), Username: name, Email: mail, Status: UserActive,
		PasswordHash: hash, Scopes: []string{ScopePlatformAdmin}, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.CreateUser(ctx, s.pool, u); err != nil {
		return BootstrapResult{}, fmt.Errorf("create bootstrap administrator: %w", err)
	}
	s.log.WarnContext(ctx, "platform administrator created from environment; change the password immediately", "user_id", u.ID)
	return BootstrapResult{Created: true, UserID: u.ID}, nil
}

// BootstrapResult reports whether the bootstrap run created an administrator.
type BootstrapResult struct {
	Created bool
	UserID  string
}

// publishChange notifies peers that authentication state changed.
func (s *Service) publishChange(ctx context.Context, tx pgx.Tx, tenantID string, userIDs ...string) {
	subjects := make([]ports.Subject, 0, len(userIDs))
	for _, id := range userIDs {
		subjects = append(subjects, ports.Subject{Type: "user", ID: id})
	}
	ev := ports.Event{Kind: EventAuthChanged, TenantID: tenantID, At: s.clock.Now(), Subjects: subjects}
	if err := (events.SQLPublisher{}).Publish(ctx, tx, ev); err != nil {
		s.log.WarnContext(ctx, "failed to publish identity change", "error", err)
	}
}

// publishAuthzChange notifies peers that authorization inputs changed.
func (s *Service) publishAuthzChange(ctx context.Context, tx pgx.Tx, tenantID string, userIDs ...string) {
	subjects := make([]ports.Subject, 0, len(userIDs))
	for _, id := range userIDs {
		subjects = append(subjects, ports.Subject{Type: "user", ID: id})
	}
	ev := ports.Event{Kind: EventAuthzChanged, TenantID: tenantID, At: s.clock.Now(), Subjects: subjects}
	if err := (events.SQLPublisher{}).Publish(ctx, tx, ev); err != nil {
		s.log.WarnContext(ctx, "failed to publish authorization change", "error", err)
	}
}

// invalidateUsers drops local cache entries after a committed change.
func (s *Service) invalidateUsers(userIDs ...string) {
	for _, id := range userIDs {
		s.cache.InvalidateUser(id)
	}
}

func (s *Service) invalidateTenant(tenantID string) {
	if tenantID != "" {
		s.cache.InvalidateTenant(tenantID)
	}
}
