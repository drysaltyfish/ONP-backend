package configsvc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultReconcileInterval bounds how long a lost notification can leave an
// instance serving a stale snapshot.
const DefaultReconcileInterval = 5 * time.Second

// Deps is the configuration service composition input.
type Deps struct {
	Pool              *pgxpool.Pool
	Registry          *Registry
	Clock             clock.Clock
	Audit             ports.AuditSink
	Log               *slog.Logger
	Publisher         events.Publisher
	ReconcileInterval time.Duration
	Usage             UsageProvider
}

// Service owns configuration storage, resolution and the limits view.
type Service struct {
	pool      *pgxpool.Pool
	registry  *Registry
	store     *store
	cache     *cache
	clock     clock.Clock
	audit     ports.AuditSink
	log       *slog.Logger
	publisher events.Publisher
	limits    *Limits
	limiter   *RateLimiter
	reconcile time.Duration
	stopOnce  sync.Once
	cancel    context.CancelFunc
	done      chan struct{}
}

// New builds the configuration service. All dependencies have safe defaults
// so composition code only passes the pool.
func New(d Deps) *Service {
	reg := d.Registry
	if reg == nil {
		reg = defaultRegistry
	}
	clk := clock.Or(d.Clock)
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	audit := ports.AuditOr(d.Audit, log)
	publisher := d.Publisher
	if publisher == nil {
		publisher = events.SQLPublisher{}
	}
	interval := d.ReconcileInterval
	if interval <= 0 {
		interval = DefaultReconcileInterval
	}
	st := &store{pool: d.Pool, reg: reg}
	s := &Service{
		pool: d.Pool, registry: reg, store: st,
		cache: newCache(st, reg, log), clock: clk, audit: audit, log: log,
		publisher: publisher, reconcile: interval,
	}
	s.limits = &Limits{svc: s, usage: d.Usage}
	s.limiter = NewRateLimiter(s.limits, func() time.Time { return clk.Now() })
	return s
}

// Registry exposes the registry used by this service.
func (s *Service) Registry() *Registry { return s.registry }

// Limits returns the limit evaluation service backed by these snapshots.
func (s *Service) Limits() *Limits { return s.limits }

// Snapshot returns the resolved view of a tenant; the empty id is the global
// view. It never queries the database on the hot path and never fails: a
// storage failure degrades to built-in defaults.
func (s *Service) Snapshot(tenantID string) *Snapshot {
	snap := s.cache.get(tenantID)
	if tenantID == "" {
		return snap
	}
	return s.applyCeilings(snap)
}

// applyCeilings resolves the read side of a limit: the effective value of a
// capped key is min(stored tenant override, global effective value). Nothing is
// written back, so a platform lowering is reported as a divergence between the
// stored value and the effective value instead of an unannounced rewrite of
// every tenant row; the next tenant write is judged against the same ceiling
// and is rejected (spec ticket 16, decision D9).
func (s *Service) applyCeilings(snap *Snapshot) *Snapshot {
	global := s.cache.get("")
	capped := []string(nil)
	for _, key := range s.registry.Keys() {
		spec, ok := s.registry.Spec(key)
		if !ok || !spec.CappedByGlobal || snap.sources[key] != SourceTenantOverride {
			continue
		}
		if snap.Int(key) > global.Int(key) {
			capped = append(capped, key)
		}
	}
	if len(capped) == 0 {
		return snap
	}
	// The cached snapshot stays immutable: the converged view is a copy.
	out := &Snapshot{
		registry:      snap.registry,
		tenantID:      snap.tenantID,
		values:        make(map[string]any, len(snap.values)),
		sources:       make(map[string]string, len(snap.sources)),
		updated:       make(map[string]time.Time, len(snap.updated)),
		tenantVersion: snap.tenantVersion,
		globalVersion: snap.globalVersion,
	}
	for key, value := range snap.values {
		out.values[key] = value
	}
	for key, source := range snap.sources {
		out.sources[key] = source
	}
	for key, at := range snap.updated {
		out.updated[key] = at
	}
	for _, key := range capped {
		// The effective value now comes from the global scope; the stored
		// override is still in the database, untouched.
		out.values[key] = global.Int(key)
		out.sources[key] = SourceGlobal
		delete(out.updated, key)
	}
	return out
}

// ReadGlobal returns the effective global entries and their sources.
func (s *Service) ReadGlobal(_ context.Context, actor Actor) ([]Entry, error) {
	if !actor.IsPlatformAdmin() {
		return nil, errScopeInsufficient()
	}
	return s.Snapshot("").Entries(), nil
}

// ReadTenant returns the effective entries of one tenant.
func (s *Service) ReadTenant(_ context.Context, actor Actor, tenantID string) ([]Entry, error) {
	if err := s.authorizeTenant(actor, tenantID); err != nil {
		return nil, err
	}
	if err := s.tenantExists(context.Background(), tenantID); err != nil {
		return nil, err
	}
	return s.Snapshot(tenantID).Entries(), nil
}

// SetGlobal writes global configuration as one atomic batch.
func (s *Service) SetGlobal(ctx context.Context, actor Actor, items []Item) ([]Entry, error) {
	if !actor.IsPlatformAdmin() {
		return nil, errScopeInsufficient()
	}
	target, verr := s.normalize(items, false)
	if verr != nil {
		return nil, verr
	}
	if _, err := s.commit(ctx, actor, ScopeGlobal, "", target, false, ActionConfigWrite); err != nil {
		return nil, err
	}
	return s.Snapshot("").Entries(), nil
}

// SetTenant writes tenant overrides as one atomic batch. A null value clears
// the override so the tenant falls back to the global value or the default.
func (s *Service) SetTenant(ctx context.Context, actor Actor, tenantID string, items []Item) ([]Entry, error) {
	if err := s.authorizeTenant(actor, tenantID); err != nil {
		return nil, err
	}
	if err := s.tenantExists(ctx, tenantID); err != nil {
		return nil, err
	}
	target, verr := s.normalize(items, true)
	if verr != nil {
		return nil, verr
	}
	if _, err := s.commit(ctx, actor, ScopeTenant, tenantID, target, false, ActionConfigWrite); err != nil {
		return nil, err
	}
	return s.Snapshot(tenantID).Entries(), nil
}

// SetTenantLimits maps the tenant PATCH limits payload onto limit.* overrides.
// It is the wiring seam for the tenant endpoint owned by the identity slice.
func (s *Service) SetTenantLimits(ctx context.Context, actor Actor, tenantID string, limits map[string]int) ([]Entry, error) {
	if len(limits) == 0 {
		return s.ReadTenant(ctx, actor, tenantID)
	}
	keys := make([]string, 0, len(limits))
	for key := range limits {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	items := make([]Item, 0, len(keys))
	for _, key := range keys {
		if spec, ok := s.registry.Spec(key); !ok || len(key) < 6 || key[:6] != "limit." || spec.Type != TypeInt {
			return nil, invalidValue(key, "not a limit key")
		}
		items = append(items, Item{Key: key, Value: json.RawMessage(strconv.Itoa(limits[key]))})
	}
	return s.SetTenant(ctx, actor, tenantID, items)
}

// Versions pages the immutable history of one scope, newest first.
func (s *Service) Versions(ctx context.Context, actor Actor, scope, tenantID string, limit int) ([]Version, error) {
	if err := s.authorizeScope(actor, scope, tenantID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	listed, listErr := s.store.history(ctx, scope, tenantID, limit)
	items, err := db.One("config version", listed, listErr)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []Version{}
	}
	return items, nil
}

// Rollback restores the complete snapshot of an old version as a new version.
func (s *Service) Rollback(ctx context.Context, actor Actor, scope, tenantID string, version int64) ([]Entry, int64, error) {
	if err := s.authorizeScope(actor, scope, tenantID); err != nil {
		return nil, 0, err
	}
	if scope == ScopeTenant {
		if err := s.tenantExists(ctx, tenantID); err != nil {
			return nil, 0, err
		}
	}
	stored, rowErr := s.store.versionRow(ctx, version)
	row, err := db.One("config version", stored, rowErr)
	if err != nil {
		return nil, 0, err
	}
	if row.scope != scope || row.tenantID != tenantID {
		return nil, 0, errs.NotFound("config version")
	}
	target := make(map[string]any, len(row.snapshot))
	for key, raw := range row.snapshot {
		if _, ok := s.registry.Spec(key); !ok {
			continue
		}
		normalized, verr := s.registry.Normalize(key, raw)
		if verr != nil {
			continue
		}
		target[key] = normalized
	}
	// A rollback is a new write: the restored practice must obey the ceiling
	// that is in force now, not the one that was in force when it was recorded.
	if scope == ScopeTenant {
		if cerr := s.tenantCeilingViolations(target); cerr != nil {
			return nil, 0, cerr
		}
	}
	res, err := s.commit(ctx, actor, scope, tenantID, target, true, ActionConfigRollback)
	if err != nil {
		return nil, 0, err
	}
	if scope == ScopeGlobal {
		return s.Snapshot("").Entries(), res.Version, nil
	}
	return s.Snapshot(tenantID).Entries(), res.Version, nil
}

// Feature is one resolved feature switch.
type Feature struct {
	Feature string `json:"feature"`
	Enabled bool   `json:"enabled"`
}

// Features returns every switch resolved for a tenant (empty = global view).
func (s *Service) Features(tenantID string) []Feature {
	snap := s.Snapshot(tenantID)
	out := make([]Feature, 0, len(s.registry.FeatureNames()))
	for _, name := range s.registry.FeatureNames() {
		out = append(out, Feature{Feature: name, Enabled: snap.Bool(FeatureKey(name))})
	}
	return out
}

// Enabled reports one switch from the cached snapshot; no database access.
func (s *Service) Enabled(tenantID, feature string) bool {
	return s.Snapshot(tenantID).Bool(FeatureKey(feature))
}

// SetFeature toggles one feature switch. Switches are global configuration.
func (s *Service) SetFeature(ctx context.Context, actor Actor, feature string, enabled bool) error {
	if !s.featureKnown(feature) {
		return invalidValue(FeatureKey(feature), "unknown feature")
	}
	items := []Item{{Key: FeatureKey(feature), Value: json.RawMessage(strconv.FormatBool(enabled))}}
	_, err := s.SetGlobal(ctx, actor, items)
	return err
}

// Start begins the reconciliation loop that repairs lost notifications.
func (s *Service) Start(ctx context.Context) {
	if s.reconcile <= 0 {
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(s.reconcile)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				dropped, err := s.cache.reconcile(loopCtx)
				if err != nil {
					s.log.WarnContext(loopCtx, "config reconciliation failed", "error", err)
					continue
				}
				if dropped > 0 {
					s.log.DebugContext(loopCtx, "config reconciliation dropped stale snapshots", "count", dropped)
				}
			}
		}
	}()
}

// Close stops the reconciliation loop.
func (s *Service) Close() {
	if s.cancel == nil {
		return
	}
	s.stopOnce.Do(func() {
		s.cancel()
		<-s.done
	})
}

// OnEvent invalidates cached snapshots published by any instance.
func (s *Service) OnEvent(_ context.Context, ev ports.Event) {
	if ev.Kind != EventConfigChanged {
		return
	}
	if ev.TenantID == "" {
		s.cache.invalidateAll()
		return
	}
	s.cache.invalidate(ev.TenantID)
}

// Timeout returns the configured request timeout for a tenant.
func (s *Service) Timeout(tenantID string) time.Duration {
	seconds := s.Snapshot(tenantID).Int(KeyRequestTimeout)
	if seconds <= 0 {
		seconds = 30
	}
	return time.Duration(seconds) * time.Second
}

// --- internals ---

func (s *Service) commit(ctx context.Context, actor Actor, scope, tenantID string, target map[string]any, replace bool, action string) (applyResult, error) {
	var res applyResult
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		applied, err := s.store.apply(ctx, tx, applyInput{
			Scope: scope, TenantID: tenantID, Target: target, Replace: replace,
			ActorID: actor.UserID, Now: s.clock.Now(), Action: action,
			Audit: s.audit, Publisher: s.publisher, RequestID: reqctx.RequestID(ctx),
		})
		if err != nil {
			return err
		}
		res = applied
		return nil
	})
	if _, err := db.One("config", res, txErr); err != nil {
		return applyResult{}, err
	}
	if scope == ScopeGlobal {
		s.cache.invalidateAll()
	} else {
		s.cache.invalidate(tenantID)
	}
	return res, nil
}

func (s *Service) normalize(items []Item, tenantScope bool) (map[string]any, *errs.Error) {
	if len(items) == 0 {
		return nil, invalidBatch([]map[string]any{{"field": "items", "reason": "at least one item is required"}})
	}
	if len(items) > maxBatchItems {
		return nil, invalidBatch([]map[string]any{{"field": "items", "reason": "at most 100 items per write"}})
	}
	fields := []map[string]any{}
	target := make(map[string]any, len(items))
	for _, item := range items {
		if item.Key == "" {
			fields = append(fields, map[string]any{"field": "key", "reason": "key is required"})
			continue
		}
		if _, duplicate := target[item.Key]; duplicate {
			fields = append(fields, map[string]any{"field": item.Key, "reason": "duplicate key in batch"})
			continue
		}
		spec, ok := s.registry.Spec(item.Key)
		if !ok {
			fields = append(fields, map[string]any{"field": item.Key, "reason": "unknown configuration key"})
			continue
		}
		if tenantScope && !spec.TenantOverridable {
			fields = append(fields, map[string]any{"field": item.Key, "reason": "key cannot be overridden per tenant"})
			continue
		}
		raw, isNull, err := decodeRaw(item.Value)
		if err != nil {
			fields = append(fields, map[string]any{"field": item.Key, "reason": "value is not valid JSON"})
			continue
		}
		if isNull {
			if !tenantScope {
				fields = append(fields, map[string]any{"field": item.Key, "reason": "value is required"})
				continue
			}
			target[item.Key] = nil
			continue
		}
		normalized, verr := s.registry.Normalize(item.Key, raw)
		if verr != nil {
			fields = append(fields, fieldErrors(verr)...)
			continue
		}
		target[item.Key] = normalized
	}
	if len(fields) > 0 {
		return nil, invalidBatch(fields)
	}
	if tenantScope {
		if cerr := s.tenantCeilingViolations(target); cerr != nil {
			return nil, cerr
		}
	}
	return target, nil
}

// tenantCeilingViolations reports every limit key whose requested tenant value
// is above the effective global value. A tenant may only lower a limit, so the
// global value is the ceiling of every override. The check runs at write time
// so an over-ceiling value is never stored; a pre-existing override that a
// later lowering overtook is resolved to the global value on read instead of
// being rewritten, and the ceiling travels with the diagnostics so a rejected
// write says which global value it collided with (spec ticket 16, D9).
func (s *Service) tenantCeilingViolations(target map[string]any) *errs.Error {
	fields := []map[string]any{}
	ceilings := map[string]any{}
	for _, key := range s.registry.Keys() {
		spec, ok := s.registry.Spec(key)
		if !ok || !spec.CappedByGlobal {
			continue
		}
		value, ok := target[key].(int64)
		if !ok {
			continue
		}
		ceiling := s.limits.Ceiling(key)
		if value <= ceiling {
			continue
		}
		ceilings[key] = ceiling
		fields = append(fields, map[string]any{
			"field":  key,
			"reason": fmt.Sprintf("value must not exceed the global value %d", ceiling),
		})
	}
	if len(fields) == 0 {
		return nil
	}
	e := invalidBatch(fields)
	e.Details["global"] = ceilings
	return e
}

func fieldErrors(e *errs.Error) []map[string]any {
	if e.Details == nil {
		return nil
	}
	list, _ := e.Details["fields"].([]map[string]any)
	return list
}

func decodeRaw(raw json.RawMessage) (any, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, true, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false, err
	}
	return v, false, nil
}

func (s *Service) featureKnown(name string) bool {
	for _, known := range s.registry.FeatureNames() {
		if known == name {
			return true
		}
	}
	return false
}

func (s *Service) authorizeTenant(actor Actor, tenantID string) error {
	if tenantID == "" {
		return errs.NotFound("tenant")
	}
	if actor.IsPlatformAdmin() {
		return nil
	}
	if actor.TenantID == tenantID && actor.IsTenantAdmin() {
		return nil
	}
	return errScopeInsufficient()
}

func (s *Service) authorizeScope(actor Actor, scope, tenantID string) error {
	switch scope {
	case ScopeGlobal:
		if !actor.IsPlatformAdmin() {
			return errScopeInsufficient()
		}
		return nil
	case ScopeTenant:
		return s.authorizeTenant(actor, tenantID)
	default:
		return invalidBatch([]map[string]any{{"field": "scope", "reason": "scope must be global or tenant"}})
	}
}

func (s *Service) tenantExists(ctx context.Context, tenantID string) error {
	var exists bool
	scanErr := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tenants WHERE id = $1)`, tenantID).Scan(&exists)
	if _, err := db.One("tenant", exists, scanErr); err != nil {
		return err
	}
	if !exists {
		return errs.NotFound("tenant")
	}
	return nil
}
