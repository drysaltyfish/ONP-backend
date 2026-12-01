package identity

import (
	"context"
	"errors"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

// Login verifies credentials and issues an access/refresh pair. Every attempt
// commits together with its audit entry, so an attempt is never stored — and a
// session is never issued — without the audit row that explains it.
func (s *Service) Login(ctx context.Context, username, password string, meta LoginMeta) (TokenPair, error) {
	now := s.clock.Now()
	name := NormalizeUsername(username)
	raw, rawErr := s.store.UsersByUsername(ctx, s.pool, name)
	candidates, err := db.One("user", raw, rawErr)
	if err != nil {
		return TokenPair{}, err
	}
	if len(candidates) == 0 {
		// Spend the same work as a real verification so the response time does
		// not reveal whether the account exists.
		s.hasher.DummyVerify(password)
		return TokenPair{}, s.rejectLogin(ctx, errInvalidCredentials(),
			s.loginAttempt(nil, nil, name, meta, false, now), "invalid_credentials")
	}
	if len(candidates) == 1 {
		locked, retry, err := s.lockState(ctx, candidates[0].ID, now)
		if err != nil {
			return TokenPair{}, err
		}
		if locked {
			return TokenPair{}, s.rejectLogin(ctx, errAccountLocked(retry),
				s.loginAttempt(candidates[0].TenantID, &candidates[0].ID, name, meta, false, now), "account_locked")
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
		return TokenPair{}, s.rejectLogin(ctx, errInvalidCredentials(),
			s.loginAttempt(candidates[0].TenantID, &candidates[0].ID, name, meta, false, now), "invalid_credentials")
	}
	user := candidates[matched]
	if len(candidates) > 1 {
		locked, retry, err := s.lockState(ctx, user.ID, now)
		if err != nil {
			return TokenPair{}, err
		}
		if locked {
			return TokenPair{}, s.rejectLogin(ctx, errAccountLocked(retry),
				s.loginAttempt(user.TenantID, &user.ID, name, meta, false, now), "account_locked")
		}
	}
	if user.Status != UserActive {
		return TokenPair{}, s.rejectLogin(ctx, errAccountDisabled(),
			s.loginAttempt(user.TenantID, &user.ID, name, meta, false, now), "account_disabled")
	}
	if user.TenantID != nil {
		tenant, err := s.store.Tenant(ctx, s.pool, *user.TenantID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			_, err = db.One("tenant", tenant, err)
			return TokenPair{}, err
		}
		if err == nil && tenant.Status == TenantSuspended {
			// The password was correct; no token is issued and the attempt is
			// not counted as a credential failure.
			return TokenPair{}, s.rejectLogin(ctx, errTenantSuspended(),
				s.loginAttempt(user.TenantID, &user.ID, name, meta, true, now), "tenant_suspended")
		}
	}
	return s.issueSession(ctx, user, s.loginAttempt(user.TenantID, &user.ID, name, meta, true, now), meta, now)
}

// newTokens signs one access token and mints one refresh token. Both steps are
// cryptographic, so their failures are always internal.
func (s *Service) newTokens(user User, now time.Time) (access, raw, hash string, err error) {
	access, _, err = s.signer.Sign(user.ID, user.TenantID, user.Scopes, user.AuthEpoch, now)
	if err != nil {
		return "", "", "", errs.Internal(err)
	}
	raw, hash, err = NewRefreshToken()
	if err != nil {
		return "", "", "", errs.Internal(err)
	}
	return access, raw, hash, nil
}

// hashPassword hashes one plaintext password. A bcrypt failure is an internal
// error: it means the process could not hash, not that the password is wrong.
func (s *Service) hashPassword(password string) (string, error) {
	hash, err := s.hasher.Hash(password)
	if err != nil {
		return "", errs.Internal(err)
	}
	return hash, nil
}

// issuePair signs an access token and starts a new refresh family inside the
// caller's transaction.
func (s *Service) issuePair(ctx context.Context, q querier, user User, now time.Time) (TokenPair, error) {
	access, raw, hash, err := s.newTokens(user, now)
	if err != nil {
		return TokenPair{}, err
	}
	familyID := s.ids.New()
	if err := s.store.InsertRefreshToken(ctx, q, RefreshToken{
		ID: s.ids.New(), TenantID: user.TenantID, UserID: user.ID, FamilyID: familyID,
		TokenHash: hash, IssuedAt: now, ExpiresAt: now.Add(RefreshTokenTTL),
	}); err != nil {
		return TokenPair{}, err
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
	var (
		pair        TokenPair
		reused      bool
		reuseUserID string
	)
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		token, tokenErr := s.store.RefreshTokenByHash(ctx, tx, HashRefresh(raw), true)
		if errors.Is(tokenErr, pgx.ErrNoRows) {
			return errTokenInvalid()
		}
		token, tokenErr = db.One("refresh_token", token, tokenErr)
		if tokenErr != nil {
			return tokenErr
		}
		if token.RevokedAt != nil || !now.Before(token.ExpiresAt) {
			return errTokenExpired()
		}
		if token.UsedAt != nil {
			if _, err := s.store.RevokeFamily(ctx, tx, token.FamilyID, now); err != nil {
				return err
			}
			if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
				TenantID: derefString(token.TenantID), ActorID: token.UserID,
				Action: "auth.refresh_reused", ResourceType: "refresh_token", ResourceID: token.ID,
			}); err != nil {
				// The replay event is a security record: revoking the family
				// without recording why would hide a token leak, so the whole
				// revocation rolls back instead.
				return err
			}
			reused = true
			reuseUserID = token.UserID
			return nil
		}
		user, userErr := s.store.User(ctx, tx, token.UserID)
		if errors.Is(userErr, pgx.ErrNoRows) {
			return errTokenInvalid()
		}
		user, userErr = db.One("user", user, userErr)
		if userErr != nil {
			return userErr
		}
		if user.Status != UserActive {
			return errAccountDisabled()
		}
		if user.TenantID != nil {
			tenant, tenantErr := s.store.Tenant(ctx, tx, *user.TenantID)
			if tenantErr != nil && !errors.Is(tenantErr, pgx.ErrNoRows) {
				_, tenantErr = db.One("tenant", tenant, tenantErr)
				return tenantErr
			}
			if tenantErr == nil && tenant.Status == TenantSuspended {
				return errTenantSuspended()
			}
		}
		access, rotatedRaw, rotatedHash, err := s.newTokens(user, now)
		if err != nil {
			return err
		}
		newID := s.ids.New()
		if err := s.store.MarkRefreshUsed(ctx, tx, token.ID, newID, now); err != nil {
			return err
		}
		if err := s.store.InsertRefreshToken(ctx, tx, RefreshToken{
			ID: newID, TenantID: user.TenantID, UserID: user.ID, FamilyID: token.FamilyID,
			TokenHash: rotatedHash, IssuedAt: now, ExpiresAt: now.Add(RefreshTokenTTL),
		}); err != nil {
			return err
		}
		pair = TokenPair{AccessToken: access, RefreshToken: rotatedRaw, ExpiresIn: int(AccessTokenTTL.Seconds())}
		return nil
	})
	if _, err := db.One("refresh_token", pair, txErr); err != nil {
		return TokenPair{}, err
	}
	if reused {
		s.invalidateUsers(reuseUserID)
		s.log.WarnContext(ctx, "refresh token replay detected; family revoked", "user_id", reuseUserID)
		return TokenPair{}, errRefreshReused()
	}
	return pair, nil
}

// Logout revokes the supplied refresh family when it belongs to the caller and
// every family of the caller otherwise. It is idempotent.
func (s *Service) Logout(ctx context.Context, userID, raw string) error {
	now := s.clock.Now()
	revoked := int64(0)
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if raw != "" {
			token, tokenErr := s.store.RefreshTokenByHash(ctx, tx, HashRefresh(raw), true)
			switch {
			case tokenErr == nil && token.UserID == userID:
				n, err := s.store.RevokeFamily(ctx, tx, token.FamilyID, now)
				if err != nil {
					return err
				}
				revoked = n
			case tokenErr != nil && !errors.Is(tokenErr, pgx.ErrNoRows):
				_, tokenErr = db.One("refresh_token", token, tokenErr)
				return tokenErr
			default:
				n, err := s.store.RevokeUserTokens(ctx, tx, userID, now)
				if err != nil {
					return err
				}
				revoked = n
			}
		} else {
			n, err := s.store.RevokeUserTokens(ctx, tx, userID, now)
			if err != nil {
				return err
			}
			revoked = n
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: "", ActorID: userID, Action: "auth.logout",
			ResourceType: "user", ResourceID: userID,
			After: map[string]any{"revoked": revoked},
		}); err != nil {
			return err
		}
		return nil
	})
	if _, err := db.One("refresh_token", RefreshToken{}, txErr); err != nil {
		return err
	}
	return nil
}

// Me returns the caller identity, groups and effective scopes.
func (s *Service) Me(ctx context.Context, userID string) (Me, error) {
	user, err := s.store.User(ctx, s.pool, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Me{}, errTokenInvalid()
	}
	user, err = db.One("user", user, err)
	if err != nil {
		return Me{}, err
	}
	listed, listErr := s.store.GroupsForUser(ctx, s.pool, userID)
	groups, err := db.One("group", listed, listErr)
	if err != nil {
		return Me{}, err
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
// A failure-window query that cannot be served is reported as an error, never
// read as "not locked": the lockout is a security control, and a database
// error is exactly the shape of a brute-force peak. The caller refuses the
// login (fail-closed) instead of verifying the password.
func (s *Service) lockState(ctx context.Context, userID string, now time.Time) (bool, int, error) {
	count, last, err := s.store.FailureWindow(ctx, s.pool, userID, now.Add(-LockWindow))
	if err != nil {
		_, classified := db.One("login attempt", 0, err)
		return false, 0, classified
	}
	if count < MaxFailures || last.IsZero() {
		return false, 0, nil
	}
	unlockAt := last.Add(LockDuration)
	if !now.Before(unlockAt) {
		return false, 0, nil
	}
	return true, fmtSeconds(unlockAt.Sub(now)), nil
}

// loginAttempt builds the attempt row for one credential check.
func (s *Service) loginAttempt(tenantID, userID *string, username string, meta LoginMeta, ok bool, now time.Time) LoginAttempt {
	return LoginAttempt{
		ID: s.ids.New(), TenantID: tenantID, UserID: userID, Username: username,
		IPHash: meta.IPHash, UAHash: meta.UAHash, Succeeded: ok, CreatedAt: now,
	}
}

// issueSession commits a successful attempt, its audit entry and the new
// refresh family in one transaction. A failure anywhere rolls the whole login
// back, so no session exists without the audit that explains it.
func (s *Service) issueSession(ctx context.Context, user User, attempt LoginAttempt, meta LoginMeta, now time.Time) (TokenPair, error) {
	var pair TokenPair
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := s.store.RecordAttempt(ctx, tx, attempt); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: derefString(user.TenantID), ActorID: user.ID,
			Action: "auth.login", ResourceType: "user", ResourceID: user.ID,
			After: map[string]any{"username": user.Username, "outcome": "success", "ip_hash": meta.IPHash},
		}); err != nil {
			return err
		}
		issued, err := s.issuePair(ctx, tx, user, now)
		if err != nil {
			return err
		}
		pair = issued
		return nil
	})
	issued, issueErr := db.One("access_token", pair, txErr)
	if issueErr != nil {
		return TokenPair{}, issueErr
	}
	return issued, nil
}

// rejectLogin commits a rejected attempt and its audit entry in one
// transaction and then returns rejected. An attempt or audit write failure
// rolls both rows back and is only logged: the client must not be able to tell
// an audit outage from rejected credentials, so a 401/403/423 answer keeps its
// status and code and never degrades into a 500.
func (s *Service) rejectLogin(ctx context.Context, rejected error, attempt LoginAttempt, reason string) error {
	userID := derefString(attempt.UserID)
	auditRejected := false
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := s.store.RecordAttempt(ctx, tx, attempt); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: derefString(attempt.TenantID), ActorID: userID,
			Action: "auth.login_failed", ResourceType: "user", ResourceID: userID,
			After: map[string]any{"username": attempt.Username, "reason": reason, "ip_hash": attempt.IPHash},
		}); err != nil {
			auditRejected = true
			return err
		}
		return nil
	})
	if txErr != nil && !auditRejected {
		s.logAttemptFailure(ctx, txErr, reason)
	}
	return rejected
}

// logAttemptFailure reports an attempt that could not be committed. The
// credential answer is unaffected; the outage is recorded for the operator and
// the alert pipeline.
func (s *Service) logAttemptFailure(ctx context.Context, err error, reason string) {
	s.log.ErrorContext(ctx, "login attempt not recorded",
		"action", "auth.login_failed", "reason", reason, "error", err)
}
