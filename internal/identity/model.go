package identity

import (
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

// Managed scopes. Platform administration is bootstrapped from the
// environment and can never be granted through the tenant management API.
const (
	ScopePlatformAdmin = "platform_admin"
	ScopeTenantAdmin   = "tenant_admin"
	ScopeMember        = "member"
)

// Tenant and user statuses.
const (
	TenantActive    = "active"
	TenantSuspended = "suspended"

	UserActive   = "active"
	UserDisabled = "disabled"
)

// MinPasswordLength is the policy minimum for every locally managed password.
const MinPasswordLength = 12

// MaxTenantNameLength and MaxGroupNameLength bound display names.
const (
	MaxTenantNameLength = 100
	MaxGroupNameLength  = 100
	MaxUsernameLength   = 64
	MaxBatchMembers     = 100
)

// Tenant is an isolation boundary.
type Tenant struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"-"`
}

// User is an account. TenantID is nil for platform administrators.
type User struct {
	ID           string    `json:"id"`
	TenantID     *string   `json:"tenant_id"`
	Username     string    `json:"username"`
	Email        string    `json:"email"`
	Status       string    `json:"status"`
	Scopes       []string  `json:"scopes"`
	ExternalID   *string   `json:"external_id"`
	IdP          *string   `json:"idp"`
	PasswordHash string    `json:"-"`
	AuthEpoch    int64     `json:"-"`
	CreatedAt    time.Time `json:"-"`
	UpdatedAt    time.Time `json:"-"`
}

// Group is a tenant-scoped collection of users.
type Group struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	MemberCount int       `json:"member_count"`
	TenantID    string    `json:"-"`
	CreatedAt   time.Time `json:"-"`
}

// Actor is the authenticated caller of a management operation.
type Actor struct {
	UserID   string
	TenantID string
	Scopes   []string
}

func (a Actor) HasScope(scope string) bool {
	for _, s := range a.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

func (a Actor) IsPlatformAdmin() bool { return a.HasScope(ScopePlatformAdmin) }
func (a Actor) IsTenantAdmin() bool   { return a.HasScope(ScopeTenantAdmin) }

// Me is the current-identity response. Apps and effective permissions are
// filled in by the authorization slice; M1 returns an empty list.
type Me struct {
	User     User     `json:"user"`
	TenantID *string  `json:"tenant_id"`
	Groups   []Group  `json:"groups"`
	Apps     []any    `json:"apps"`
	Scopes   []string `json:"scopes"`
}

// TokenPair is returned by login and refresh.
type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// LoginMeta carries non-credential request context for attempt records.
type LoginMeta struct {
	IPHash string
	UAHash string
}

// CreateTenantRequest creates a tenant and its first administrator.
type CreateTenantRequest struct {
	Name          string `json:"name"`
	AdminUsername string `json:"admin_username"`
	AdminEmail    string `json:"admin_email"`
	AdminPassword string `json:"admin_password"`
}

// PatchTenantRequest updates a tenant. Limits are reserved for the
// configuration slice and are rejected with validation.limits_not_supported.
type PatchTenantRequest struct {
	Name   *string        `json:"name"`
	Status *string        `json:"status"`
	Limits map[string]int `json:"limits"`
}

// CreateUserRequest creates a tenant member.
type CreateUserRequest struct {
	Username string   `json:"username"`
	Email    string   `json:"email"`
	Password string   `json:"password"`
	GroupIDs []string `json:"group_ids"`
}

// PatchUserRequest updates email, status, groups and scopes. A nil field is
// untouched; an explicit group_ids array replaces the whole membership set.
type PatchUserRequest struct {
	Email    *string   `json:"email"`
	Status   *string   `json:"status"`
	GroupIDs *[]string `json:"group_ids"`
	Scopes   *[]string `json:"scopes"`
}

// BatchItem is one entry of a batch write result.
type BatchItem struct {
	Index  int        `json:"index"`
	Status string     `json:"status"`
	Error  *itemError `json:"error,omitempty"`
}

type itemError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// BatchWriteResult reports an all-or-nothing batch of group membership writes.
type BatchWriteResult struct {
	Succeeded bool        `json:"succeeded"`
	Applied   int         `json:"applied"`
	Results   []BatchItem `json:"results"`
}

// NormalizeUsername trims surrounding whitespace; case-insensitive lookups are
// performed in SQL so stored casing is preserved for display.
func NormalizeUsername(s string) string { return strings.TrimSpace(s) }

// NormalizeEmail lowercases and trims an address.
func NormalizeEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// ValidatePassword enforces the shared minimum length policy.
func ValidatePassword(password string) error {
	if len([]rune(password)) < MinPasswordLength {
		return errs.Fields("password must be at least 12 characters",
			[]map[string]any{errs.FieldError("password", "must be at least 12 characters")})
	}
	return nil
}

// ValidateEmail checks that the address parses and normalizes to something
// stable.
func ValidateEmail(email string) error {
	if strings.TrimSpace(email) == "" {
		return fieldInvalid("email", "email is required")
	}
	if _, err := mail.ParseAddress(email); err != nil {
		return fieldInvalid("email", "invalid email address")
	}
	return nil
}

// ValidateUsername checks the username shape.
func ValidateUsername(username string) error {
	name := NormalizeUsername(username)
	switch {
	case name == "":
		return fieldInvalid("username", "username is required")
	case len([]rune(name)) > MaxUsernameLength:
		return fieldInvalid("username", "username is too long")
	case strings.ContainsAny(name, " \t\r\n"):
		return fieldInvalid("username", "username must not contain whitespace")
	}
	return nil
}

// ValidateTenantName checks a tenant display name.
func ValidateTenantName(name string) error {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return fieldInvalid("name", "name is required")
	case len([]rune(name)) > MaxTenantNameLength:
		return fieldInvalid("name", "name is too long")
	}
	return nil
}

// ValidateGroupName checks a group display name.
func ValidateGroupName(name string) error {
	name = strings.TrimSpace(name)
	switch {
	case name == "":
		return fieldInvalid("name", "name is required")
	case len([]rune(name)) > MaxGroupNameLength:
		return fieldInvalid("name", "name is too long")
	}
	return nil
}

func fieldInvalid(field, reason string) *errs.Error {
	return errs.Fields(reason, []map[string]any{errs.FieldError(field, reason)})
}

func validStatus(value string, allowed ...string) bool {
	for _, a := range allowed {
		if value == a {
			return true
		}
	}
	return false
}

// validateGrantableScopes rejects platform scopes and unknown values. Only a
// platform administrator may ever hold platform_admin, and that is decided at
// bootstrap, never through the tenant API.
func validateGrantableScopes(scopes []string) error {
	for _, s := range scopes {
		switch s {
		case ScopeTenantAdmin, ScopeMember:
		case ScopePlatformAdmin:
			return errs.Forbidden("scope.insufficient", "platform scopes cannot be granted")
		default:
			return fieldInvalid("scopes", "unsupported scope: "+s)
		}
	}
	return nil
}

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// Token and authentication errors rendered through the single envelope.

func errTokenInvalid() *errs.Error {
	return errs.Unauthorized("auth.token_invalid", "invalid token")
}

func errTokenMissing() *errs.Error {
	return errs.Unauthorized("auth.token_missing", "missing bearer token")
}

func errTokenExpired() *errs.Error {
	return errs.Unauthorized("auth.token_expired", "token expired")
}

func errInvalidCredentials() *errs.Error {
	return errs.Unauthorized("auth.invalid_credentials", "invalid username or password")
}

func errAccountDisabled() *errs.Error {
	return errs.Unauthorized("auth.account_disabled", "account is disabled")
}

func errRefreshReused() *errs.Error {
	return errs.Unauthorized("auth.refresh_reused", "refresh token was already used")
}

func errScopeInsufficient() *errs.Error {
	return errs.Forbidden("scope.insufficient", "insufficient scope")
}

func errTenantSuspended() *errs.Error {
	return errs.Forbidden("tenant.suspended", "tenant is suspended")
}

func errNotFound(resource string) *errs.Error {
	return errs.New("resource.not_found", http.StatusNotFound, resource+" not found")
}

// errAccountLocked carries the Retry-After hint in the error itself: the
// header is written by errs.Write, while the detail stays part of the
// documented error body.
func errAccountLocked(retrySeconds int) *errs.Error {
	if retrySeconds < 1 {
		retrySeconds = 1
	}
	e := errs.New("auth.account_locked", http.StatusLocked, "account is locked")
	e.Details = map[string]any{"retry_after": retrySeconds}
	e.Header = http.Header{"Retry-After": {strconv.Itoa(retrySeconds)}}
	return e
}
