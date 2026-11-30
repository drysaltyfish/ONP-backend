package identity

import (
	"context"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
)

// Login verifies credentials and issues an access/refresh pair.
func (s *Service) Login(ctx context.Context, username, password string, meta LoginMeta) (TokenPair, error) {
	now := s.clock.Now()
	name := NormalizeUsername(username)
	candidates, err := s.store.UsersByUsername(ctx, s.pool, name)
	if err != nil {
		return TokenPair{}, errs.Internal(err)
	}
	if len(candidates) == 0 {
		// Spend the same work as a real verification so the response time does
		// not reveal whether the account exists.
		s.hasher.DummyVerify(password)
		s.recordAttempt(ctx, nil, nil, name, meta, false, now)
		return TokenPair{}, errInvalidCredentials()
	}
	if len(candidates) == 1 {
		if locked, retry := s.lockState(ctx, candidates[0].ID, now); locked {
			s.recordAttempt(ctx, candidates[0].TenantID, &candidates[0].ID, name, meta, false, now)
			return TokenPair{}, errAccountLocked(retry)
		}
	}
	matched := -1
	for i := range candidates {
		if s.hasher.Verify(candidates[i].PasswordHash, password) {
			matched = i
			break
		}
	}
	if matched < 0 {
		tenant, userID := candidates[0].TenantID, &candidates[0].ID
		s.recordAttempt(ctx, tenant, userID, name, meta, false, now)
		return TokenPair{}, errInvalidCredentials()
	}
	user := candidates[matched]
	if len(candidates) > 1 {
		if locked, retry := s.lockState(ctx, user.ID, now); locked {
			s.recordAttempt(ctx, user.TenantID, &user.ID, name, meta, false, now)
			return TokenPair{}, errAccountLocked(retry)
		}
	}
	if user.Status != UserActive {
		s.recordAttempt(ctx, user.TenantID, &user.ID, name, meta, false, now)
		return TokenPair{}, errAccountDisabled()
	}
	if user.TenantID != nil {
		tenant, err := s.store.Tenant(ctx, s.pool, *user.TenantID)
		if err != nil && !isNoRows(err) {
			return TokenPair{}, errs.Internal(err)
		}
		if err == nil && tenant.Status == TenantSuspended {
			// The password was correct; no token is issued and the attempt is
			// not counted as a credential failure.
			s.recordAttempt(ctx, user.TenantID, &user.ID, name, meta, true, now)
			return TokenPair{}, errTenantSuspended()
		}
	}
	s.recordAttempt(ctx, user.TenantID, &user.ID, name, meta, true, now)
	return s.issuePair(ctx, user, now)
}

// issuePair signs an access token and starts a new refresh family.
func (s *Service) issuePair(ctx context.Context, user User, now time.Time) (TokenPair, error) {
	access, _, err := s.signer.Sign(user.ID, user.TenantID, user.Scopes, user.AuthEpoch, now)
	if err != nil {
		return TokenPair{}, errs.Internal(err)
	}
	raw, hash, err := NewRefreshToken()
	if err != nil {
		return TokenPair{}, errs.Internal(err)
	}
	familyID := s.ids.New()
	if err := s.store.InsertRefreshToken(ctx, s.pool, RefreshToken{
		ID: s.ids.New(), TenantID: user.TenantID, UserID: user.ID, FamilyID: familyID,
		TokenHash: hash, IssuedAt: now, ExpiresAt: now.Add(RefreshTokenTTL),
	}); err != nil {
		return TokenPair{}, errs.Internal(err)
	}
	return TokenPair{AccessToken: access, RefreshToken: raw, ExpiresIn: int(AccessTokenTTL.Seconds())}, nil
}

// Refresh rotates a refresh token inside one transaction. Replay of an already
// used token revokes the whole family and is audited.
func (s *Service) Refresh(ctx context.Context, raw string) (TokenPair, error) {
	if raw == "" {
		return TokenPair{}, errTokenInvalid()
	}
	now := s.clock.Now()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return TokenPair{}, errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	token, err := s.store.RefreshTokenByHash(ctx, tx, HashRefresh(raw), true)
	if err != nil {
		if isNoRows(err) {
			return TokenPair{}, errTokenInvalid()
		}
		return TokenPair{}, errs.Internal(err)
	}
	if token.RevokedAt != nil || !now.Before(token.ExpiresAt) {
		return TokenPair{}, errTokenExpired()
	}
	if token.UsedAt != nil {
		if _, err := s.store.RevokeFamily(ctx, tx, token.FamilyID, now); err != nil {
			return TokenPair{}, errs.Internal(err)
		}
		s.auditEvent(ctx, tx, ports.AuditEvent{
			TenantID: derefString(token.TenantID), ActorID: token.UserID,
			Action: "auth.refresh_reused", ResourceType: "refresh_token", ResourceID: token.ID,
		})
		if err := tx.Commit(ctx); err != nil {
			return TokenPair{}, errs.Internal(err)
		}
		s.invalidateUsers(token.UserID)
		s.log.WarnContext(ctx, "refresh token replay detected; family revoked", "user_id", token.UserID)
		return TokenPair{}, errRefreshReused()
	}
	user, err := s.store.User(ctx, tx, token.UserID)
	if err != nil {
		if isNoRows(err) {
			return TokenPair{}, errTokenInvalid()
		}
		return TokenPair{}, errs.Internal(err)
	}
	if user.Status != UserActive {
		return TokenPair{}, errAccountDisabled()
	}
	if user.TenantID != nil {
		tenant, err := s.store.Tenant(ctx, tx, *user.TenantID)
		if err != nil && !isNoRows(err) {
			return TokenPair{}, errs.Internal(err)
		}
		if err == nil && tenant.Status == TenantSuspended {
			return TokenPair{}, errTenantSuspended()
		}
	}
	access, _, err := s.signer.Sign(user.ID, user.TenantID, user.Scopes, user.AuthEpoch, now)
	if err != nil {
		return TokenPair{}, errs.Internal(err)
	}
	rotatedRaw, rotatedHash, err := NewRefreshToken()
	if err != nil {
		return TokenPair{}, errs.Internal(err)
	}
	newID := s.ids.New()
	if err := s.store.MarkRefreshUsed(ctx, tx, token.ID, newID, now); err != nil {
		return TokenPair{}, errs.Internal(err)
	}
	if err := s.store.InsertRefreshToken(ctx, tx, RefreshToken{
		ID: newID, TenantID: user.TenantID, UserID: user.ID, FamilyID: token.FamilyID,
		TokenHash: rotatedHash, IssuedAt: now, ExpiresAt: now.Add(RefreshTokenTTL),
	}); err != nil {
		return TokenPair{}, errs.Internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return TokenPair{}, errs.Internal(err)
	}
	return TokenPair{AccessToken: access, RefreshToken: rotatedRaw, ExpiresIn: int(AccessTokenTTL.Seconds())}, nil
}

// Logout revokes the supplied refresh family when it belongs to the caller and
// every family of the caller otherwise. It is idempotent.
func (s *Service) Logout(ctx context.Context, userID, raw string) error {
	now := s.clock.Now()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errs.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	revoked := int64(0)
	if raw != "" {
		token, err := s.store.RefreshTokenByHash(ctx, tx, HashRefresh(raw), true)
		switch {
		case err == nil && token.UserID == userID:
			revoked, err = s.store.RevokeFamily(ctx, tx, token.FamilyID, now)
			if err != nil {
				return errs.Internal(err)
			}
		case err != nil && !isNoRows(err):
			return errs.Internal(err)
		default:
			revoked, err = s.store.RevokeUserTokens(ctx, tx, userID, now)
			if err != nil {
				return errs.Internal(err)
			}
		}
	} else {
		revoked, err = s.store.RevokeUserTokens(ctx, tx, userID, now)
		if err != nil {
			return errs.Internal(err)
		}
	}
	s.auditEvent(ctx, tx, ports.AuditEvent{
		TenantID: "", ActorID: userID, Action: "auth.logout",
		ResourceType: "user", ResourceID: userID,
		After: map[string]any{"revoked": revoked},
	})
	if err := tx.Commit(ctx); err != nil {
		return errs.Internal(err)
	}
	return nil
}

// Me returns the caller identity, groups and effective scopes.
func (s *Service) Me(ctx context.Context, userID string) (Me, error) {
	user, err := s.store.User(ctx, s.pool, userID)
	if err != nil {
		if isNoRows(err) {
			return Me{}, errTokenInvalid()
		}
		return Me{}, errs.Internal(err)
	}
	groups, err := s.store.GroupsForUser(ctx, s.pool, userID)
	if err != nil {
		return Me{}, errs.Internal(err)
	}
	apps := []any{}
	if s.apps != nil && user.TenantID != nil {
		listed, err := s.apps.AppsForUser(ctx, *user.TenantID, userID)
		if err != nil {
			return Me{}, errs.Internal(err)
		}
		if listed != nil {
			apps = listed
		}
	}
	return Me{
		User:     user,
		TenantID: user.TenantID,
		Groups:   groups,
		Apps:     apps,
		Scopes:   nonNilStrings(user.Scopes),
	}, nil
}

// lockState reports whether an account is locked and for how many seconds.
func (s *Service) lockState(ctx context.Context, userID string, now time.Time) (bool, int) {
	count, last, err := s.store.FailureWindow(ctx, s.pool, userID, now.Add(-LockWindow))
	if err != nil || count < MaxFailures || last.IsZero() {
		return false, 0
	}
	unlockAt := last.Add(LockDuration)
	if !now.Before(unlockAt) {
		return false, 0
	}
	return true, fmtSeconds(unlockAt.Sub(now))
}

func (s *Service) recordAttempt(ctx context.Context, tenantID *string, userID *string, username string, meta LoginMeta, ok bool, now time.Time) {
	err := s.store.RecordAttempt(ctx, s.pool, LoginAttempt{
		ID: s.ids.New(), TenantID: tenantID, UserID: userID, Username: username,
		IPHash: meta.IPHash, UAHash: meta.UAHash, Succeeded: ok, CreatedAt: now,
	})
	if err != nil {
		s.log.WarnContext(ctx, "failed to record login attempt", "error", err)
	}
}
