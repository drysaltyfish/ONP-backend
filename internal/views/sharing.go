package views

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/configsvc"
	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/events"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/policy"
	"github.com/jackc/pgx/v5"
)

// The sharing surface of a view (ticket 10, D2.5/D2.6/D2.7/D8.3): the
// restricted visibility with its subject whitelist and the share tokens that
// unlock one view for an authenticated caller.
//
// Two rules shape everything here:
//
//   - a token unlocks the visibility and the configuration of its view only.
//     The record pipeline still decides rows and fields from the caller, so a
//     token never widens a permission.
//   - a personal view stays creator-only: subjects are never consulted for it
//     and no binding changes that.

// SubjectType names a whitelist principal type of a restricted view.
type SubjectType string

const (
	// SubjectUser names one tenant member.
	SubjectUser SubjectType = "user"
	// SubjectGroup names one tenant group: every current member is a subject.
	SubjectGroup SubjectType = "group"
)

// Subject is one whitelist entry of a restricted view.
type Subject struct {
	Type SubjectType `json:"type"`
	ID   string      `json:"id"`
}

// SubjectInput is one requested whitelist entry of a sharing update.
type SubjectInput struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// Sharing is the sharing state of one view.
type Sharing struct {
	ViewID     string     `json:"view_id"`
	Visibility Visibility `json:"visibility"`
	Subjects   []Subject  `json:"subjects"`
}

// SharingInput is the request body of the sharing update.
type SharingInput struct {
	Visibility string         `json:"visibility"`
	Subjects   []SubjectInput `json:"subjects"`
}

// TokenInput is the request body of share token creation. An absent expiry
// uses DefaultShareTokenTTL.
type TokenInput struct {
	ExpiresAt *time.Time `json:"expires_at"`
}

// CreatedShareToken is the only response that ever carries the plaintext
// secret of a share token: the database stores its SHA-256 hash only.
type CreatedShareToken struct {
	ID        string     `json:"id"`
	Token     string     `json:"token"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// DefaultShareTokenTTL bounds a share token that does not name an expiry.
const DefaultShareTokenTTL = 30 * 24 * time.Hour

// shareTokenBytes is the entropy of a share token secret.
const shareTokenBytes = 32

// Sharing returns the visibility and the subject whitelist of one view.
func (s *Service) Sharing(ctx context.Context, viewID string) (Sharing, error) {
	_, located, err := s.locatedForManage(ctx, viewID)
	if err != nil {
		return Sharing{}, err
	}
	return sharingOf(located), nil
}

// UpdateSharing stores the visibility and the whitelist of one view. A
// restricted view must name at least one subject; public and personal views
// carry no whitelist, so their stored entries are cleared.
func (s *Service) UpdateSharing(ctx context.Context, viewID string, in SharingInput) (Sharing, error) {
	sub, located, err := s.locatedForManage(ctx, viewID)
	if err != nil {
		return Sharing{}, err
	}
	visibility, subjects, err := s.normalizeSharing(ctx, located.table.TenantID, in)
	if err != nil {
		return Sharing{}, err
	}
	var updated Sharing
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		row, rowErr := viewByIDForUpdate(ctx, tx, sub.TenantID, viewID)
		current, err := db.One("view", row, rowErr)
		if err != nil {
			return err
		}
		before, err := subjectsByView(ctx, tx, sub.TenantID, current.ID)
		if err != nil {
			return err
		}
		now := s.now()
		if err := replaceViewSubjects(ctx, tx, current.ID, subjects, now); err != nil {
			return err
		}
		if err := updateViewVisibility(ctx, tx, sub.TenantID, current.ID, visibility, now); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: current.TenantID, Action: "view.share.update",
			ResourceType: "view", ResourceID: current.ID,
			Before: map[string]any{"visibility": string(current.Visibility), "subjects": subjectPayload(before)},
			After:  map[string]any{"visibility": string(visibility), "subjects": subjectPayload(subjects)},
		}); err != nil {
			return err
		}
		s.publishAuthzChanged(ctx, tx, current.TenantID)
		updated = Sharing{ViewID: current.ID, Visibility: visibility, Subjects: subjects}
		return nil
	})
	if _, err := db.One("view", View{}, txErr); err != nil {
		return Sharing{}, err
	}
	return updated, nil
}

// CreateShareToken mints one share token of a view. The plaintext secret is
// returned exactly once; only its hash reaches the database.
func (s *Service) CreateShareToken(ctx context.Context, viewID string, in TokenInput) (CreatedShareToken, error) {
	_, located, err := s.locatedForManage(ctx, viewID)
	if err != nil {
		return CreatedShareToken{}, err
	}
	expiresAt, err := s.tokenExpiry(in.ExpiresAt)
	if err != nil {
		return CreatedShareToken{}, err
	}
	secret, hash, err := newShareTokenSecret()
	if err != nil {
		return CreatedShareToken{}, errs.Internal(err)
	}
	token := shareTokenRow{
		ID: s.ids.New(), TenantID: located.table.TenantID, ViewID: located.view.ID,
		CreatedBy: actorID(ctx), ExpiresAt: &expiresAt, CreatedAt: s.now(),
	}
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := insertShareToken(ctx, tx, token, hash); err != nil {
			return err
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: token.TenantID, Action: "view.share.token.create",
			ResourceType: "view", ResourceID: token.ViewID,
			After: map[string]any{"token_id": token.ID, "expires_at": expiresAt},
		}); err != nil {
			return err
		}
		s.publishAuthzChanged(ctx, tx, token.TenantID)
		return nil
	})
	if _, err := db.One("share token", shareTokenRow{}, txErr); err != nil {
		return CreatedShareToken{}, err
	}
	return CreatedShareToken{ID: token.ID, Token: secret, ExpiresAt: &expiresAt}, nil
}

// RevokeShareToken revokes one token of a view. Revocation is immediate: every
// shared read checks the row, so the next request fails with
// view.share_token_invalid. Revoking an already revoked token is a no-op.
func (s *Service) RevokeShareToken(ctx context.Context, viewID, tokenID string) error {
	sub, located, err := s.locatedForManage(ctx, viewID)
	if err != nil {
		return err
	}
	row, rowErr := shareTokenByID(ctx, s.pool, sub.TenantID, located.view.ID, tokenID)
	stored, err := db.One("share token", row, rowErr)
	if err != nil {
		return err
	}
	if stored.RevokedAt != nil {
		return nil
	}
	txErr := db.InTx(ctx, s.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		revoked, err := revokeShareToken(ctx, tx, sub.TenantID, stored.ViewID, stored.ID, s.now())
		if err != nil {
			return err
		}
		if !revoked {
			return nil
		}
		if err := s.auditor.Record(ctx, tx, ports.AuditEvent{
			TenantID: stored.TenantID, Action: "view.share.token.revoke",
			ResourceType: "view", ResourceID: stored.ViewID,
			After: map[string]any{"token_id": stored.ID},
		}); err != nil {
			return err
		}
		s.publishAuthzChanged(ctx, tx, stored.TenantID)
		return nil
	})
	if _, err := db.One("share token", shareTokenRow{}, txErr); err != nil {
		return err
	}
	return nil
}

// RecordsByToken reads one page of a view through a share token. The token
// unlocks the visibility and the configuration of the view; the caller still
// needs view:read and the record pipeline still applies the row predicate and
// the field trimming of the caller (D2.7/D8.3).
func (s *Service) RecordsByToken(ctx context.Context, token string, params PageParams) (Page, error) {
	if s.records == nil {
		return Page{}, errs.Internal(errors.New("views: the record read pipeline is not configured"))
	}
	sub, err := s.subject(ctx)
	if err != nil {
		return Page{}, err
	}
	viewID, err := s.viewIDForToken(ctx, sub.TenantID, token)
	if err != nil {
		return Page{}, err
	}
	located, err := s.load(ctx, sub.TenantID, viewID)
	if err != nil {
		return Page{}, err
	}
	if err := s.checkView(ctx, sub, located, policy.PermViewRead); err != nil {
		return Page{}, err
	}
	// The visibility gate is deliberately absent: the token is the unlock. The
	// record pipeline below is the same one the authenticated view read uses.
	return s.readPage(ctx, located, params)
}

// --- internals ---

// locatedForManage loads a view for a management action: view:manage on that
// view and visibility of the view itself. A restricted view that does not name
// the caller is refused with view.forbidden, a personal view of someone else
// stays a 404.
func (s *Service) locatedForManage(ctx context.Context, viewID string) (policy.Subject, viewContext, error) {
	sub, err := s.subject(ctx)
	if err != nil {
		return policy.Subject{}, viewContext{}, err
	}
	located, err := s.load(ctx, sub.TenantID, viewID)
	if err != nil {
		return policy.Subject{}, viewContext{}, err
	}
	if err := s.checkView(ctx, sub, located, policy.PermViewManage); err != nil {
		return policy.Subject{}, viewContext{}, err
	}
	if err := requireVisible(located, sub); err != nil {
		return policy.Subject{}, viewContext{}, err
	}
	return sub, located, nil
}

// normalizeSharing validates the requested visibility and whitelist. The
// subjects are checked against the tenant inside the request, so a caller
// cannot share a view with a principal of another tenant.
func (s *Service) normalizeSharing(ctx context.Context, tenantID string, in SharingInput) (Visibility, []Subject, error) {
	visibility, err := parseShareVisibility(in.Visibility)
	if err != nil {
		return "", nil, err
	}
	subjects, err := normalizeSubjects(in.Subjects)
	if err != nil {
		return "", nil, err
	}
	if visibility != VisibilityRestricted {
		// Only a restricted view has a whitelist: public and personal views
		// carry none, and a personal view stays creator-only whatever is sent.
		return visibility, nil, nil
	}
	if len(subjects) == 0 {
		return "", nil, errRestrictedSubjectsRequired()
	}
	if err := s.requireSubjects(ctx, tenantID, subjects); err != nil {
		return "", nil, err
	}
	return visibility, subjects, nil
}

// requireSubjects refuses a whitelist entry that does not belong to the
// tenant. An unknown principal and one of another tenant get the same answer:
// the endpoint never reports whether an id exists elsewhere.
func (s *Service) requireSubjects(ctx context.Context, tenantID string, subjects []Subject) error {
	for _, subject := range subjects {
		exists, err := subjectExists(ctx, s.pool, tenantID, subject.Type, subject.ID)
		if err != nil {
			return err
		}
		if !exists {
			return errValidation("a subject does not exist in this tenant",
				[]map[string]any{errFieldDiagnostic("subjects", "subject does not exist in this tenant")})
		}
	}
	return nil
}

// tokenExpiry resolves the expiry of a new token and refuses a past one.
func (s *Service) tokenExpiry(requested *time.Time) (time.Time, error) {
	now := s.now()
	expires := now.Add(DefaultShareTokenTTL)
	if requested != nil {
		expires = requested.UTC()
	}
	if !expires.After(now) {
		return time.Time{}, errValidation("expires_at must be in the future",
			[]map[string]any{errFieldDiagnostic("expires_at", "expires_at must be in the future")})
	}
	return expires, nil
}

// viewIDForToken resolves a presented secret to its view. An unknown, revoked,
// expired or foreign token is the same 403: the caller cannot tell them apart.
func (s *Service) viewIDForToken(ctx context.Context, tenantID, token string) (string, error) {
	secret := strings.TrimSpace(token)
	if secret == "" {
		return "", errShareTokenInvalid()
	}
	row, rowErr := shareTokenByHash(ctx, s.pool, hashShareToken(secret))
	stored, err := db.One("share token", row, rowErr)
	if err != nil {
		// A token that is not stored, one of another tenant, a revoked one and
		// an expired one all answer the same 403, so the endpoint is not an
		// oracle about which tokens exist. The database classifier stays the
		// only place that turns a missing row into an API error: this only
		// renames its generic 404 into the contract code of D2.7.
		if typed, ok := errs.As(err); ok && typed.Code == "resource.not_found" {
			return "", errShareTokenInvalid()
		}
		return "", err
	}
	if stored.TenantID != tenantID || stored.RevokedAt != nil {
		return "", errShareTokenInvalid()
	}
	if stored.ExpiresAt != nil && !s.now().Before(*stored.ExpiresAt) {
		return "", errShareTokenInvalid()
	}
	return stored.ViewID, nil
}

// publishAuthzChanged notifies peers that the sharing of a view changed, so
// their authorization caches are dropped. A lost notification costs at most one
// cache TTL of staleness, so it is never fatal.
func (s *Service) publishAuthzChanged(ctx context.Context, tx pgx.Tx, tenantID string) {
	ev := ports.Event{Kind: policy.EventAuthzChanged, TenantID: tenantID, At: s.now()}
	if err := (events.SQLPublisher{}).Publish(ctx, tx, ev); err != nil {
		s.log.WarnContext(ctx, "failed to publish view sharing change", "error", err)
	}
}

func sharingOf(located viewContext) Sharing {
	subjects := make([]Subject, 0, len(located.subjects))
	subjects = append(subjects, located.subjects...)
	return Sharing{ViewID: located.view.ID, Visibility: located.view.Visibility, Subjects: subjects}
}

// subjectPayload renders a whitelist for an audit summary: the row ids, never
// a secret.
func subjectPayload(subjects []Subject) []map[string]any {
	out := make([]map[string]any, 0, len(subjects))
	for _, subject := range subjects {
		out = append(out, map[string]any{"type": string(subject.Type), "id": subject.ID})
	}
	return out
}

func parseShareVisibility(raw string) (Visibility, error) {
	visibility := Visibility(strings.TrimSpace(raw))
	switch visibility {
	case VisibilityPublic, VisibilityPersonal, VisibilityRestricted:
		return visibility, nil
	default:
		return "", errValidation("visibility must be public, personal or restricted",
			[]map[string]any{errFieldDiagnostic("visibility", "visibility must be public, personal or restricted")})
	}
}

func normalizeSubjects(in []SubjectInput) ([]Subject, error) {
	seen := make(map[string]struct{}, len(in))
	out := make([]Subject, 0, len(in))
	for _, entry := range in {
		subjectType := SubjectType(strings.TrimSpace(entry.Type))
		if subjectType != SubjectUser && subjectType != SubjectGroup {
			return nil, errValidation("subject type must be user or group",
				[]map[string]any{errFieldDiagnostic("subjects", "subject type must be user or group")})
		}
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			return nil, errValidation("subject id is required",
				[]map[string]any{errFieldDiagnostic("subjects", "subject id is required")})
		}
		key := string(subjectType) + ":" + id
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, Subject{Type: subjectType, ID: id})
	}
	return out, nil
}

// newShareTokenSecret returns the plaintext secret and the hash that is stored.
func newShareTokenSecret() (string, string, error) {
	raw := make([]byte, shareTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	secret := base64.RawURLEncoding.EncodeToString(raw)
	return secret, hashShareToken(secret), nil
}

func hashShareToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// --- handlers ---

func (s *Service) handleGetSharing(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	sharing, err := s.Sharing(r.Context(), httpx.PathParam(r, "view_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: sharing}, nil
}

func (s *Service) handleUpdateSharing(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in SharingInput
	if err := httpx.Decode(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	sharing, err := s.UpdateSharing(r.Context(), httpx.PathParam(r, "view_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: sharing}, nil
}

func (s *Service) handleCreateShareToken(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	var in TokenInput
	if err := httpx.DecodeOptional(w, r, &in); err != nil {
		return httpx.Result{}, err
	}
	created, err := s.CreateShareToken(r.Context(), httpx.PathParam(r, "view_id"), in)
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusCreated, Body: created}, nil
}

func (s *Service) handleRevokeShareToken(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	if err := s.RevokeShareToken(r.Context(), httpx.PathParam(r, "view_id"), httpx.PathParam(r, "token_id")); err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusNoContent}, nil
}

func (s *Service) handleSharedRecords(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	both, err := pagination.ForBoth(r, configsvc.PageLimitProvider(s.config), reqctx.TenantID(r.Context()))
	if err != nil {
		return httpx.Result{}, err
	}
	page, err := s.RecordsByToken(r.Context(), httpx.PathParam(r, "token"), PageParams{
		Limit: both.Limit, Offset: both.OffsetPointer(), Cursor: both.Cursor,
	})
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: viewRecordsResponse{
		Page:            pagination.NewBothPage(page.Items, page.Total, page.NextCursor),
		Groups:          page.Groups,
		GroupsTruncated: page.GroupsTruncated,
		Warnings:        page.Warnings,
	}}, nil
}
