package policy

import (
	"container/list"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultCacheTTL is the reconciliation interval of the decision cache. It is
// the cross-instance bound, not the revocation latency: on the instance that
// performed the change the cache is invalidated after commit, so the next
// request already sees it (F-PRM-006, F-PRM-008); another instance relies on
// the authz.changed notification and a missed notification is corrected within
// this window (ADR-0003, spec.md §3).
const DefaultCacheTTL = 5 * time.Second

// defaultCacheCapacity bounds process memory. Eviction is LRU and never
// changes a decision: a miss simply reloads the grants.
const defaultCacheCapacity = 20000

// cacheKey is the loader's full filter tuple: tenant, user, resource type and
// id, plus the app, table and view the grants are loaded for. The last three
// are part of Store.Grants' WHERE clause, so a key that omitted them would
// answer a question it was never computed for (the entry of one app or table
// served for another). The epoch makes invalidation atomic: entries written for
// an older epoch can never be read again.
type cacheKey struct {
	TenantID     string
	UserID       string
	ResourceType ResourceType
	ResourceID   string
	AppID        string
	TableID      string
	ViewID       string
	Epoch        int64
}

type cacheItem struct {
	key      cacheKey
	grants   []Grant
	loadedAt time.Time
}

// decisionCache is a process-local LRU of resolved grants keyed by subject and
// resource. It only caches database reads, never decisions, so every decision
// still runs through Evaluate.
type decisionCache struct {
	mu       sync.Mutex
	capacity int
	lru      *list.List
	items    map[cacheKey]*list.Element
	epochs   map[string]int64
	ttl      time.Duration
	now      func() time.Time
	hits     atomic.Int64
	misses   atomic.Int64
}

func newDecisionCache(ttl time.Duration, now func() time.Time) *decisionCache {
	if ttl <= 0 {
		ttl = DefaultCacheTTL
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &decisionCache{
		capacity: defaultCacheCapacity,
		lru:      list.New(),
		items:    map[cacheKey]*list.Element{},
		epochs:   map[string]int64{},
		ttl:      ttl,
		now:      now,
	}
}

// get returns the cached grants of one subject on one resource. The resource
// carries the app, table and view the grants were loaded for, which is what
// separates two entries that share a type and id.
func (c *decisionCache) get(tenantID, userID string, res Resource) ([]Grant, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := cacheKey{
		TenantID: tenantID, UserID: userID,
		ResourceType: res.Type, ResourceID: res.ID,
		AppID: res.AppID, TableID: res.TableID, ViewID: res.ViewID,
		Epoch: c.epochs[tenantID],
	}
	element, ok := c.items[key]
	if !ok {
		c.misses.Add(1)
		return nil, false
	}
	item := element.Value.(*cacheItem)
	if c.now().Sub(item.loadedAt) > c.ttl {
		c.lru.Remove(element)
		delete(c.items, key)
		c.misses.Add(1)
		return nil, false
	}
	c.lru.MoveToFront(element)
	c.hits.Add(1)
	return item.grants, true
}

// epoch returns the current invalidation epoch of a tenant.
func (c *decisionCache) epoch(tenantID string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epochs[tenantID]
}

// put stores the grants of one subject/resource pair under the epoch observed
// before the load started. If the epoch moved while the query was in flight,
// the grants are dropped: storing them would resurrect a stale decision.
func (c *decisionCache) put(tenantID, userID string, res Resource, epoch int64, grants []Grant) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epochs[tenantID] != epoch {
		return
	}
	key := cacheKey{
		TenantID: tenantID, UserID: userID,
		ResourceType: res.Type, ResourceID: res.ID,
		AppID: res.AppID, TableID: res.TableID, ViewID: res.ViewID,
		Epoch: epoch,
	}
	if element, ok := c.items[key]; ok {
		element.Value.(*cacheItem).grants = grants
		element.Value.(*cacheItem).loadedAt = c.now()
		c.lru.MoveToFront(element)
		return
	}
	c.items[key] = c.lru.PushFront(&cacheItem{key: key, grants: grants, loadedAt: c.now()})
	for c.lru.Len() > c.capacity {
		oldest := c.lru.Back()
		if oldest == nil {
			break
		}
		c.lru.Remove(oldest)
		delete(c.items, oldest.Value.(*cacheItem).key)
	}
}

// invalidateTenant bumps the tenant epoch and drops its cached grants.
func (c *decisionCache) invalidateTenant(tenantID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epochs[tenantID]++
	for key, element := range c.items {
		if key.TenantID == tenantID {
			c.lru.Remove(element)
			delete(c.items, key)
		}
	}
}

// invalidateAll drops every cached grant; used when a notification arrives
// without a tenant id.
func (c *decisionCache) invalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for tenantID := range c.epochs {
		c.epochs[tenantID]++
	}
	c.lru.Init()
	c.items = map[cacheKey]*list.Element{}
}

// stats reports cache counters for tests and benchmarks.
func (c *decisionCache) stats() (hits, misses int64) {
	return c.hits.Load(), c.misses.Load()
}
