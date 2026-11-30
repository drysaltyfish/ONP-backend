package configsvc

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Snapshot is an immutable resolved view of one scope. Reads are lock free
// and never touch the database.
type Snapshot struct {
	registry      *Registry
	tenantID      string
	values        map[string]any
	sources       map[string]string
	updated       map[string]time.Time
	tenantVersion int64
	globalVersion int64
}

// Value returns the effective value of a key.
func (s *Snapshot) Value(key string) any {
	if v, ok := s.values[key]; ok {
		return v
	}
	if spec, ok := s.registry.Spec(key); ok {
		return spec.Default
	}
	return nil
}

// Int returns an integer key, falling back to its registered default.
func (s *Snapshot) Int(key string) int64 {
	if v, ok := s.values[key].(int64); ok {
		return v
	}
	if spec, ok := s.registry.Spec(key); ok {
		if d, ok := spec.Default.(int64); ok {
			return d
		}
	}
	return 0
}

// Bool returns a boolean key, falling back to its registered default.
func (s *Snapshot) Bool(key string) bool {
	if v, ok := s.values[key].(bool); ok {
		return v
	}
	if spec, ok := s.registry.Spec(key); ok {
		if d, ok := spec.Default.(bool); ok {
			return d
		}
	}
	return false
}

// String returns a string key, falling back to its registered default.
func (s *Snapshot) String(key string) string {
	if v, ok := s.values[key].(string); ok {
		return v
	}
	if spec, ok := s.registry.Spec(key); ok {
		if d, ok := spec.Default.(string); ok {
			return d
		}
	}
	return ""
}

// Entries projects the snapshot into registry order.
func (s *Snapshot) Entries() []Entry {
	keys := s.registry.Keys()
	out := make([]Entry, 0, len(keys))
	for _, key := range keys {
		e := Entry{Key: key, Value: s.Value(key), Source: s.sources[key]}
		if e.Source == "" {
			e.Source = SourceDefault
		}
		if at, ok := s.updated[key]; ok {
			t := at
			e.UpdatedAt = &t
		}
		out = append(out, e)
	}
	return out
}

type holder struct {
	ptr   atomic.Pointer[Snapshot]
	build sync.Mutex
}

// cache keeps one snapshot per scope and rebuilds it lazily after
// invalidation. The hot read path is a sync.Map lookup plus one atomic load.
type cache struct {
	store    *store
	registry *Registry
	log      *slog.Logger
	entries  sync.Map // tenant id -> *holder; "" is the global view
}

func newCache(st *store, reg *Registry, log *slog.Logger) *cache {
	return &cache{store: st, registry: reg, log: log}
}

func (c *cache) holder(key string) *holder {
	if v, ok := c.entries.Load(key); ok {
		return v.(*holder)
	}
	h := &holder{}
	actual, _ := c.entries.LoadOrStore(key, h)
	return actual.(*holder)
}

// get returns the cached snapshot, rebuilding it when absent. A database
// failure degrades to defaults rather than failing the request.
func (c *cache) get(tenantID string) *Snapshot {
	h := c.holder(tenantID)
	if snap := h.ptr.Load(); snap != nil {
		return snap
	}
	h.build.Lock()
	defer h.build.Unlock()
	if snap := h.ptr.Load(); snap != nil {
		return snap
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	snap, err := c.build(ctx, tenantID)
	if err != nil {
		if c.log != nil {
			c.log.Warn("config snapshot unavailable; serving defaults", "tenant_id", tenantID, "error", err)
		}
		return c.defaults(tenantID)
	}
	h.ptr.Store(snap)
	return snap
}

func (c *cache) defaults(tenantID string) *Snapshot {
	snap := &Snapshot{registry: c.registry, tenantID: tenantID, values: map[string]any{}, sources: map[string]string{}, updated: map[string]time.Time{}}
	return snap
}

func (c *cache) build(ctx context.Context, tenantID string) (*Snapshot, error) {
	rows, err := c.store.rows(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	globalValues := map[string]any{}
	tenantValues := map[string]any{}
	updated := map[string]time.Time{}
	for _, r := range rows {
		if _, ok := c.registry.Spec(r.Key); !ok {
			continue
		}
		normalized, nerr := c.registry.Normalize(r.Key, r.Value)
		if nerr != nil {
			if c.log != nil {
				c.log.Warn("ignoring invalid stored config value", "key", r.Key, "error", nerr)
			}
			continue
		}
		if r.Scope == ScopeTenant {
			if tenantID == "" {
				continue
			}
			tenantValues[r.Key] = normalized
			updated[r.Key] = r.UpdatedAt
			continue
		}
		globalValues[r.Key] = normalized
		updated[r.Key] = r.UpdatedAt
	}
	globalVersion, tenantVersion, err := c.store.versions(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	snap := &Snapshot{
		registry:      c.registry,
		tenantID:      tenantID,
		values:        make(map[string]any, len(globalValues)+len(tenantValues)),
		sources:       make(map[string]string, len(globalValues)+len(tenantValues)),
		updated:       updated,
		globalVersion: globalVersion,
		tenantVersion: tenantVersion,
	}
	for _, key := range c.registry.Keys() {
		switch {
		case tenantValues[key] != nil:
			snap.values[key] = tenantValues[key]
			snap.sources[key] = SourceTenantOverride
		case globalValues[key] != nil:
			snap.values[key] = globalValues[key]
			snap.sources[key] = SourceGlobal
		default:
			spec, _ := c.registry.Spec(key)
			snap.values[key] = spec.Default
			snap.sources[key] = SourceDefault
		}
	}
	return snap, nil
}

// invalidate drops one tenant view. The empty key addresses the global view.
func (c *cache) invalidate(tenantID string) {
	c.entries.Delete(tenantID)
}

// invalidateAll drops every cached view after a global change.
func (c *cache) invalidateAll() {
	c.entries.Range(func(key, _ any) bool {
		c.entries.Delete(key)
		return true
	})
}

// reconcile compares committed versions with the cached ones and drops stale
// views. It covers notifications lost while a listener was disconnected.
func (c *cache) reconcile(ctx context.Context) (int, error) {
	perTenant, globalVersion, err := c.store.allVersions(ctx)
	if err != nil {
		return 0, err
	}
	dropped := 0
	c.entries.Range(func(rawKey, rawHolder any) bool {
		key := rawKey.(string)
		snap := rawHolder.(*holder).ptr.Load()
		if snap == nil {
			return true
		}
		stale := snap.globalVersion != globalVersion
		if !stale && key != "" {
			stale = snap.tenantVersion != perTenant[key]
		}
		if stale {
			c.entries.Delete(key)
			dropped++
		}
		return true
	})
	return dropped, nil
}
