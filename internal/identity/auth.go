package identity

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/clock"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/server"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Event kinds published for cache invalidation across instances. The values are
// defined once in platform/events: the bus dispatches by string kind, so the
// literal is a contract shared with the policy slice and cannot live in two
// places without one of them silently missing the other's notifications.
const (
	EventAuthChanged  = events.KindAuthChanged
	EventAuthzChanged = events.KindAuthzChanged
)

// sessionEntry is the cached authentication snapshot of one user.
type sessionEntry struct {
	UserID       string
	TenantID     *string
	Scopes       []string
	Epoch        int64
	Status       string
	TenantStatus string
	Missing      bool
	LoadedAt     time.Time
}

// SessionCache caches authentication state for a short reconciliation window.
// Notifications invalidate entries immediately; the TTL bounds staleness when a
// notification is lost.
type SessionCache struct {
	mu      sync.RWMutex
	entries map[string]sessionEntry
	ttl     time.Duration
	now     func() time.Time
}

// NewSessionCache builds a cache with the given reconciliation TTL.
func NewSessionCache(ttl time.Duration, now func() time.Time) *SessionCache {
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &SessionCache{entries: map[string]sessionEntry{}, ttl: ttl, now: now}
}

func (c *SessionCache) get(userID string) (sessionEntry, bool) {
	c.mu.RLock()
	e, ok := c.entries[userID]
	c.mu.RUnlock()
	if !ok || c.now().Sub(e.LoadedAt) > c.ttl {
		return sessionEntry{}, false
	}
	return e, true
}

func (c *SessionCache) put(e sessionEntry) {
	c.mu.Lock()
	c.entries[e.UserID] = e
	c.mu.Unlock()
}

// InvalidateUser drops the cached snapshot of one user.
func (c *SessionCache) InvalidateUser(userID string) {
	c.mu.Lock()
	delete(c.entries, userID)
	c.mu.Unlock()
}

// InvalidateTenant drops every cached snapshot belonging to a tenant.
func (c *SessionCache) InvalidateTenant(tenantID string) {
	c.mu.Lock()
	for id, e := range c.entries {
		if e.TenantID != nil && *e.TenantID == tenantID {
			delete(c.entries, id)
		}
	}
	c.mu.Unlock()
}

// Authenticator validates bearer tokens against cached user and tenant state.
type Authenticator struct {
	signer *Signer
	store  *Store
	pool   *pgxpool.Pool
	cache  *SessionCache
	clock  clock.Clock
}

// Authenticate implements server.Authenticator.
func (a *Authenticator) Authenticate(ctx context.Context, token string) (server.Principal, error) {
	claims, err := a.signer.Parse(token)
	if err != nil {
		return server.Principal{}, err
	}
	entry, err := a.snapshot(ctx, claims.Subject)
	if err != nil {
		return server.Principal{}, err
	}
	if entry.Missing || entry.Status != UserActive {
		return server.Principal{}, errTokenInvalid()
	}
	if entry.Epoch != claims.AuthEpoch {
		return server.Principal{}, errTokenInvalid()
	}
	if derefString(entry.TenantID) != derefString(claims.TenantID) {
		return server.Principal{}, errTokenInvalid()
	}
	if entry.TenantStatus == TenantSuspended {
		return server.Principal{}, errTenantSuspended()
	}
	return server.Principal{
		UserID:    entry.UserID,
		TenantID:  derefString(entry.TenantID),
		Scopes:    nonNilStrings(entry.Scopes),
		AuthEpoch: entry.Epoch,
	}, nil
}

func (a *Authenticator) snapshot(ctx context.Context, userID string) (sessionEntry, error) {
	if e, ok := a.cache.get(userID); ok {
		return e, nil
	}
	e, err := a.load(ctx, userID)
	if err != nil {
		return sessionEntry{}, err
	}
	a.cache.put(e)
	return e, nil
}

func (a *Authenticator) load(ctx context.Context, userID string) (sessionEntry, error) {
	entry := sessionEntry{UserID: userID, LoadedAt: a.clock.Now()}
	u, err := a.store.User(ctx, a.pool, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		entry.Missing = true
		return entry, nil
	}
	u, err = db.One("user", u, err)
	if err != nil {
		return sessionEntry{}, err
	}
	entry.TenantID = u.TenantID
	entry.Scopes = u.Scopes
	entry.Epoch = u.AuthEpoch
	entry.Status = u.Status
	if u.TenantID != nil {
		t, err := a.store.Tenant(ctx, a.pool, *u.TenantID)
		if errors.Is(err, pgx.ErrNoRows) {
			entry.Missing = true
			return entry, nil
		}
		t, err = db.One("tenant", t, err)
		if err != nil {
			return sessionEntry{}, err
		}
		entry.TenantStatus = t.Status
	}
	return entry, nil
}
