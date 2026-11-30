package identity

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// querier is satisfied by both a connection pool and an open transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Store owns every SQL statement for the identity domain. Callers pass a pool
// for single statements or a transaction when work must be atomic.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore wraps a connection pool.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const tenantColumns = `id, name, status, created_at, updated_at`
const userColumns = `id, COALESCE(tenant_id, ''), username, email, status, password_hash,
	scopes, auth_epoch, COALESCE(external_id, ''), COALESCE(idp, ''), created_at, updated_at`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTenant(row rowScanner) (Tenant, error) {
	var t Tenant
	err := row.Scan(&t.ID, &t.Name, &t.Status, &t.CreatedAt, &t.UpdatedAt)
	return t, err
}

func scanUser(row rowScanner) (User, error) {
	var (
		u          User
		tenant     string
		externalID string
		idp        string
	)
	if err := row.Scan(&u.ID, &tenant, &u.Username, &u.Email, &u.Status, &u.PasswordHash,
		&u.Scopes, &u.AuthEpoch, &externalID, &idp, &u.CreatedAt, &u.UpdatedAt); err != nil {
		return User{}, err
	}
	if tenant != "" {
		v := tenant
		u.TenantID = &v
	}
	if externalID != "" {
		v := externalID
		u.ExternalID = &v
	}
	if idp != "" {
		v := idp
		u.IdP = &v
	}
	if u.Scopes == nil {
		u.Scopes = []string{}
	}
	return u, nil
}

// --- tenants ---

// CreateTenant inserts a tenant row.
func (s *Store) CreateTenant(ctx context.Context, q querier, t Tenant) error {
	_, err := q.Exec(ctx, `INSERT INTO tenants (id, name, status, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5)`, t.ID, t.Name, t.Status, t.CreatedAt, t.UpdatedAt)
	return err
}

// Tenant loads one tenant.
func (s *Store) Tenant(ctx context.Context, q querier, id string) (Tenant, error) {
	return scanTenant(q.QueryRow(ctx, `SELECT `+tenantColumns+` FROM tenants WHERE id=$1`, id))
}

// TenantForUpdate locks one tenant row for the duration of the transaction.
func (s *Store) TenantForUpdate(ctx context.Context, q querier, id string) (Tenant, error) {
	return scanTenant(q.QueryRow(ctx, `SELECT `+tenantColumns+` FROM tenants WHERE id=$1 FOR UPDATE`, id))
}

// ListTenants pages every tenant ordered by creation.
func (s *Store) ListTenants(ctx context.Context, q querier, limit, offset int) ([]Tenant, int, error) {
	var total int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM tenants`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := q.Query(ctx, `SELECT `+tenantColumns+` FROM tenants ORDER BY created_at, id LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]Tenant, 0, limit)
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, t)
	}
	return out, total, rows.Err()
}

// UpdateTenant writes the mutable tenant fields.
func (s *Store) UpdateTenant(ctx context.Context, q querier, t Tenant) error {
	_, err := q.Exec(ctx, `UPDATE tenants SET name=$2, status=$3, updated_at=$4 WHERE id=$1`,
		t.ID, t.Name, t.Status, t.UpdatedAt)
	return err
}

// --- users ---

// CreateUser inserts a user row.
func (s *Store) CreateUser(ctx context.Context, q querier, u User) error {
	var externalID, idp any
	if u.ExternalID != nil {
		externalID = *u.ExternalID
	}
	if u.IdP != nil {
		idp = *u.IdP
	}
	_, err := q.Exec(ctx, `INSERT INTO users
		(id, tenant_id, username, email, status, password_hash, scopes, auth_epoch, external_id, idp, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		u.ID, nullableString(u.TenantID), u.Username, u.Email, u.Status, u.PasswordHash,
		nonNilStrings(u.Scopes), u.AuthEpoch, externalID, idp, u.CreatedAt, u.UpdatedAt)
	return err
}

// User loads one user by ID.
func (s *Store) User(ctx context.Context, q querier, id string) (User, error) {
	return scanUser(q.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id=$1`, id))
}

// UserForUpdate locks one user row.
func (s *Store) UserForUpdate(ctx context.Context, q querier, id string) (User, error) {
	return scanUser(q.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE id=$1 FOR UPDATE`, id))
}

// UsersByUsername resolves every account sharing a username, because usernames
// are unique per tenant rather than globally.
func (s *Store) UsersByUsername(ctx context.Context, q querier, username string) ([]User, error) {
	rows, err := q.Query(ctx, `SELECT `+userColumns+` FROM users WHERE lower(username)=lower($1) ORDER BY created_at, id`, username)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ListUsers pages the users of one tenant.
func (s *Store) ListUsers(ctx context.Context, q querier, tenantID string, limit, offset int) ([]User, int, error) {
	var total int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM users WHERE tenant_id=$1`, tenantID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := q.Query(ctx, `SELECT `+userColumns+` FROM users WHERE tenant_id=$1 ORDER BY created_at, id LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]User, 0, limit)
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, u)
	}
	return out, total, rows.Err()
}

// UpdateUser writes email, status, scopes and epoch.
func (s *Store) UpdateUser(ctx context.Context, q querier, u User) error {
	_, err := q.Exec(ctx, `UPDATE users SET email=$2, status=$3, scopes=$4, auth_epoch=$5, updated_at=$6 WHERE id=$1`,
		u.ID, u.Email, u.Status, nonNilStrings(u.Scopes), u.AuthEpoch, u.UpdatedAt)
	return err
}

// UpdatePassword sets a new hash and epoch.
func (s *Store) UpdatePassword(ctx context.Context, q querier, id, hash string, epoch int64, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE users SET password_hash=$2, auth_epoch=$3, updated_at=$4 WHERE id=$1`,
		id, hash, epoch, at)
	return err
}

// CountPlatformAdmins reports how many platform administrators exist.
func (s *Store) CountPlatformAdmins(ctx context.Context, q querier) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM users WHERE $1 = ANY(scopes)`, ScopePlatformAdmin).Scan(&n)
	return n, err
}

// IdentityTaken reports whether the username or email already exists anywhere.
// Bootstrap uses the system-wide view so an existing account is never shadowed.
func (s *Store) IdentityTaken(ctx context.Context, q querier, username, email string) (bool, bool, error) {
	var nameTaken, emailTaken bool
	err := q.QueryRow(ctx, `SELECT
		EXISTS(SELECT 1 FROM users WHERE lower(username)=lower($1)),
		EXISTS(SELECT 1 FROM users WHERE lower(email)=lower($2) AND $2 <> '')`,
		username, email).Scan(&nameTaken, &emailTaken)
	return nameTaken, emailTaken, err
}

// UsersByIDs loads the users of one tenant matching the given IDs.
func (s *Store) UsersByIDs(ctx context.Context, q querier, tenantID string, ids []string) ([]User, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, `SELECT `+userColumns+` FROM users WHERE tenant_id=$1 AND id = ANY($2) ORDER BY created_at, id`, tenantID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// --- groups ---

// CreateGroup inserts a group row.
func (s *Store) CreateGroup(ctx context.Context, q querier, g Group) error {
	_, err := q.Exec(ctx, `INSERT INTO groups (id, tenant_id, name, created_at) VALUES ($1,$2,$3,$4)`,
		g.ID, g.TenantID, g.Name, g.CreatedAt)
	return err
}

const groupSelect = `SELECT g.id, g.name, COALESCE(c.n, 0), g.tenant_id, g.created_at
	FROM groups g LEFT JOIN (SELECT group_id, count(*) AS n FROM group_members GROUP BY group_id) c ON c.group_id = g.id`

func scanGroup(row rowScanner) (Group, error) {
	var g Group
	err := row.Scan(&g.ID, &g.Name, &g.MemberCount, &g.TenantID, &g.CreatedAt)
	return g, err
}

// Group loads one group with its member count.
func (s *Store) Group(ctx context.Context, q querier, id string) (Group, error) {
	return scanGroup(q.QueryRow(ctx, groupSelect+` WHERE g.id=$1`, id))
}

// GroupForUpdate locks one group row.
func (s *Store) GroupForUpdate(ctx context.Context, q querier, id string) (Group, error) {
	return scanGroup(q.QueryRow(ctx, `SELECT id, name, 0, tenant_id, created_at FROM groups WHERE id=$1 FOR UPDATE`, id))
}

// ListGroups pages the groups of one tenant.
func (s *Store) ListGroups(ctx context.Context, q querier, tenantID string, limit, offset int) ([]Group, int, error) {
	var total int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM groups WHERE tenant_id=$1`, tenantID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := q.Query(ctx, groupSelect+` WHERE g.tenant_id=$1 ORDER BY g.created_at, g.id LIMIT $2 OFFSET $3`, tenantID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := make([]Group, 0, limit)
	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, g)
	}
	return out, total, rows.Err()
}

// RenameGroup changes a group name.
func (s *Store) RenameGroup(ctx context.Context, q querier, id, name string) error {
	_, err := q.Exec(ctx, `UPDATE groups SET name=$2 WHERE id=$1`, id, name)
	return err
}

// DeleteGroup removes a group; memberships cascade.
func (s *Store) DeleteGroup(ctx context.Context, q querier, id string) (int64, error) {
	tag, err := q.Exec(ctx, `DELETE FROM groups WHERE id=$1`, id)
	return tag.RowsAffected(), err
}

// GroupsForUser lists the groups a user belongs to.
func (s *Store) GroupsForUser(ctx context.Context, q querier, userID string) ([]Group, error) {
	rows, err := q.Query(ctx, `SELECT g.id, g.name, COALESCE(c.n,0), g.tenant_id, g.created_at
		FROM group_members m
		JOIN groups g ON g.id = m.group_id
		LEFT JOIN (SELECT group_id, count(*) AS n FROM group_members GROUP BY group_id) c ON c.group_id = g.id
		WHERE m.user_id=$1 ORDER BY g.created_at, g.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Group{}
	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GroupMembers lists the users of a group.
func (s *Store) GroupMembers(ctx context.Context, q querier, groupID string) ([]User, error) {
	rows, err := q.Query(ctx, `SELECT `+prefixedUserColumns+` FROM group_members m JOIN users u ON u.id=m.user_id
		WHERE m.group_id=$1 ORDER BY u.created_at, u.id`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

const prefixedUserColumns = `u.id, COALESCE(u.tenant_id, ''), u.username, u.email, u.status, u.password_hash,
	u.scopes, u.auth_epoch, COALESCE(u.external_id, ''), COALESCE(u.idp, ''), u.created_at, u.updated_at`

// AddGroupMembers inserts memberships, ignoring existing pairs, and returns the
// number of newly created rows.
func (s *Store) AddGroupMembers(ctx context.Context, q querier, groupID, tenantID string, userIDs []string, at time.Time) (int64, error) {
	if len(userIDs) == 0 {
		return 0, nil
	}
	tag, err := q.Exec(ctx, `INSERT INTO group_members (group_id, user_id, tenant_id, joined_at)
		SELECT $1, u, $3, $4 FROM unnest($2::text[]) AS u
		ON CONFLICT (group_id, user_id) DO NOTHING`, groupID, userIDs, tenantID, at)
	return tag.RowsAffected(), err
}

// RemoveGroupMembers deletes memberships and returns the number removed.
func (s *Store) RemoveGroupMembers(ctx context.Context, q querier, groupID string, userIDs []string) (int64, error) {
	if len(userIDs) == 0 {
		return 0, nil
	}
	tag, err := q.Exec(ctx, `DELETE FROM group_members WHERE group_id=$1 AND user_id = ANY($2)`, groupID, userIDs)
	return tag.RowsAffected(), err
}

// ReplaceUserGroups makes the given group set the complete membership of a user
// inside one tenant.
func (s *Store) ReplaceUserGroups(ctx context.Context, q querier, userID, tenantID string, groupIDs []string, at time.Time) error {
	if _, err := q.Exec(ctx, `DELETE FROM group_members WHERE user_id=$1 AND tenant_id=$2 AND NOT (group_id = ANY($3))`,
		userID, tenantID, groupIDs); err != nil {
		return err
	}
	if len(groupIDs) == 0 {
		return nil
	}
	_, err := q.Exec(ctx, `INSERT INTO group_members (group_id, user_id, tenant_id, joined_at)
		SELECT g, $1, $2, $4 FROM unnest($3::text[]) AS g
		ON CONFLICT (group_id, user_id) DO NOTHING`, userID, tenantID, groupIDs, at)
	return err
}

// GroupsByIDs loads the groups of one tenant matching the IDs.
func (s *Store) GroupsByIDs(ctx context.Context, q querier, tenantID string, ids []string) ([]Group, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx, groupSelect+` WHERE g.tenant_id=$1 AND g.id = ANY($2)`, tenantID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// --- login attempts ---

// LoginAttempt is one authentication attempt record.
type LoginAttempt struct {
	ID        string
	TenantID  *string
	UserID    *string
	Username  string
	IPHash    string
	UAHash    string
	Succeeded bool
	CreatedAt time.Time
}

// RecordAttempt appends an attempt row.
func (s *Store) RecordAttempt(ctx context.Context, q querier, a LoginAttempt) error {
	_, err := q.Exec(ctx, `INSERT INTO login_attempts
		(id, tenant_id, user_id, username, ip_hash, ua_hash, succeeded, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		a.ID, nullableString(a.TenantID), nullableString(a.UserID), a.Username, a.IPHash, a.UAHash, a.Succeeded, a.CreatedAt)
	return err
}

// FailureWindow counts failures for a user since 'since' that follow the most
// recent successful login, and reports the newest failure time.
func (s *Store) FailureWindow(ctx context.Context, q querier, userID string, since time.Time) (int, time.Time, error) {
	var (
		count int
		last  pgtype.Timestamptz
	)
	err := q.QueryRow(ctx, `SELECT count(*), max(created_at) FROM login_attempts a
		WHERE a.user_id=$1 AND a.succeeded=false AND a.created_at > $2
		AND a.created_at > COALESCE(
			(SELECT max(b.created_at) FROM login_attempts b WHERE b.user_id=$1 AND b.succeeded=true),
			to_timestamp(0))`, userID, since).Scan(&count, &last)
	if err != nil {
		return 0, time.Time{}, err
	}
	if last.Valid {
		return count, last.Time, nil
	}
	return count, time.Time{}, nil
}

// --- refresh tokens ---

// RefreshToken is one rotation family member.
type RefreshToken struct {
	ID         string
	TenantID   *string
	UserID     string
	FamilyID   string
	TokenHash  string
	IssuedAt   time.Time
	ExpiresAt  time.Time
	UsedAt     *time.Time
	RevokedAt  *time.Time
	ReplacedBy *string
}

// InsertRefreshToken stores a hashed refresh token.
func (s *Store) InsertRefreshToken(ctx context.Context, q querier, t RefreshToken) error {
	var replaced any
	if t.ReplacedBy != nil {
		replaced = *t.ReplacedBy
	}
	_, err := q.Exec(ctx, `INSERT INTO refresh_tokens
		(id, tenant_id, user_id, family_id, token_hash, issued_at, expires_at, replaced_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		t.ID, nullableString(t.TenantID), t.UserID, t.FamilyID, t.TokenHash, t.IssuedAt, t.ExpiresAt, replaced)
	return err
}

// RefreshTokenByHash loads a token row, optionally locking it.
func (s *Store) RefreshTokenByHash(ctx context.Context, q querier, hash string, forUpdate bool) (RefreshToken, error) {
	sql := `SELECT id, COALESCE(tenant_id,''), user_id, family_id, token_hash, issued_at, expires_at, used_at, revoked_at, COALESCE(replaced_by,'')
		FROM refresh_tokens WHERE token_hash=$1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	var (
		t        RefreshToken
		tenant   string
		usedAt   pgtype.Timestamptz
		revoked  pgtype.Timestamptz
		replaced string
	)
	if err := q.QueryRow(ctx, sql, hash).Scan(&t.ID, &tenant, &t.UserID, &t.FamilyID, &t.TokenHash,
		&t.IssuedAt, &t.ExpiresAt, &usedAt, &revoked, &replaced); err != nil {
		return RefreshToken{}, err
	}
	if tenant != "" {
		v := tenant
		t.TenantID = &v
	}
	if usedAt.Valid {
		v := usedAt.Time
		t.UsedAt = &v
	}
	if revoked.Valid {
		v := revoked.Time
		t.RevokedAt = &v
	}
	if replaced != "" {
		v := replaced
		t.ReplacedBy = &v
	}
	return t, nil
}

// MarkRefreshUsed marks a token as rotated to its replacement.
func (s *Store) MarkRefreshUsed(ctx context.Context, q querier, id, replacedBy string, at time.Time) error {
	_, err := q.Exec(ctx, `UPDATE refresh_tokens SET used_at=$2, replaced_by=$3 WHERE id=$1 AND used_at IS NULL`, id, at, replacedBy)
	return err
}

// RevokeFamily revokes every live token in a family.
func (s *Store) RevokeFamily(ctx context.Context, q querier, familyID string, at time.Time) (int64, error) {
	tag, err := q.Exec(ctx, `UPDATE refresh_tokens SET revoked_at=$2 WHERE family_id=$1 AND revoked_at IS NULL`, familyID, at)
	return tag.RowsAffected(), err
}

// RevokeUserTokens revokes every live token of a user.
func (s *Store) RevokeUserTokens(ctx context.Context, q querier, userID string, at time.Time) (int64, error) {
	tag, err := q.Exec(ctx, `UPDATE refresh_tokens SET revoked_at=$2 WHERE user_id=$1 AND revoked_at IS NULL`, userID, at)
	return tag.RowsAffected(), err
}

// --- helpers ---

func nullableString(v *string) any {
	if v == nil || *v == "" {
		return nil
	}
	return *v
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// uniqueConstraint returns the PostgreSQL constraint name of a 23505 error.
func uniqueConstraint(err error) (string, bool) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return pgErr.ConstraintName, true
	}
	return "", false
}

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }
