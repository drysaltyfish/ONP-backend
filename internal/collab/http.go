package collab

import (
	"net/http"
	"strings"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// Routes describes the collaboration endpoint. The handshake authenticates
// itself (the access token may travel in the query string because browsers
// cannot set Authorization on a WebSocket upgrade), so the route is public to
// the bearer middleware and outside the request/response timeout: the
// connection lives until the client leaves.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/collab", s.handleHandshake).Public(),
	}
}

// handleHandshake authenticates the request and upgrades it only when every
// handshake check passed. No error path upgrades: the client must never
// receive a hello it cannot act on.
func (s *Service) handleHandshake(w http.ResponseWriter, r *http.Request) {
	if s.auth == nil || s.data == nil || s.record == nil {
		errs.Write(w, r, errs.Internal(errHandshakeConfig()))
		return
	}
	token := handshakeToken(r)
	if token == "" {
		errs.Write(w, r, handshakeError(CodeTokenMissing, "missing bearer token"))
		return
	}
	principal, err := s.auth.Authenticate(r.Context(), token)
	if err != nil {
		errs.Write(w, r, handshakeErrorOf(err))
		return
	}
	tableID := strings.TrimSpace(r.URL.Query().Get("table_id"))
	if tableID == "" {
		errs.Write(w, r, errs.New(CodeValidation, http.StatusUnprocessableEntity, "table_id is required"))
		return
	}
	status, err := s.store.tenantStatus(r.Context(), principal.TenantID)
	if err != nil {
		errs.Write(w, r, errs.Internal(err))
		return
	}
	if status != "" && status != "active" {
		errs.Write(w, r, handshakeError(CodeTenantSuspended, "the tenant is not active"))
		return
	}
	ctx := reqctx.WithTenantID(r.Context(), principal.TenantID)
	ctx = reqctx.WithUserID(ctx, principal.UserID)
	ctx = reqctx.WithScopes(ctx, principal.Scopes)
	ctx = reqctx.WithAuthEpoch(ctx, principal.AuthEpoch)
	table, err := s.data.GetTable(ctx, tableID)
	if err != nil {
		errs.Write(w, r, handshakeTableError(err))
		return
	}
	if !s.reserve(principal.TenantID, s.connectionLimit(principal.TenantID)) {
		w.Header().Set("Retry-After", "1")
		errs.Write(w, r, errs.New("limit.rate_exceeded", http.StatusTooManyRequests,
			"the tenant reached limit.collab_connections"))
		return
	}
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		// The upgrader already answered the client.
		s.release(principal.TenantID)
		return
	}
	sess := newSession(s, conn, table, sessionPrincipal{
		UserID: principal.UserID, TenantID: principal.TenantID, Scopes: principal.Scopes,
		AuthEpoch: principal.AuthEpoch, RequestID: reqctx.RequestID(ctx),
	}, table.Seq, s.limitsFor(principal.TenantID))
	if !s.addSession(sess) {
		sess.closeWith(CloseGoingAway, "server shutting down", "", "")
		s.release(principal.TenantID)
		return
	}
	defer func() {
		s.removeSession(sess)
		s.release(sess.tenantID)
		sess.reportDrops()
	}()
	hello, err := encode(helloFrame{
		Type: FrameHello, TableID: table.ID, Seq: table.Seq, SessionID: sess.id,
		HeartbeatSecond: int(s.heartbeat.Seconds()), ResumeMaxOps: sess.limits.ResumeMaxOps,
	})
	if err != nil {
		sess.closeWith(CloseTryAgain, "internal error", "internal.error", "hello could not be encoded")
		return
	}
	// hello must be the first frame on the wire: it is queued before the session
	// subscribes, so no broadcast can overtake it.
	sess.out.push(outFrame{data: hello, hello: true})
	s.subscribe(sess)
	sess.run()
}

// handshakeToken extracts the access token from the Authorization header or,
// because a browser cannot set headers on a WebSocket handshake, from the
// access_token query parameter (never logged).
func handshakeToken(r *http.Request) string {
	header := r.Header.Get("Authorization")
	if strings.HasPrefix(header, "Bearer ") {
		if token := strings.TrimSpace(strings.TrimPrefix(header, "Bearer ")); token != "" {
			return token
		}
	}
	return strings.TrimSpace(r.URL.Query().Get("access_token"))
}

// handshakeError is a handshake failure: 403, no upgrade.
func handshakeError(code, message string) *errs.Error {
	return errs.New(code, http.StatusForbidden, message)
}

// handshakeErrorOf forces every authentication failure of this channel to 403
// (the REST endpoints keep the platform's 401) while preserving the code that
// tells the client whether refreshing the token can help.
func handshakeErrorOf(err error) *errs.Error {
	if typed, ok := errs.As(err); ok {
		return errs.New(typed.Code, http.StatusForbidden, typed.Message)
	}
	return errs.Internal(err)
}

// handshakeTableError maps a failed table lookup: a missing, deleted or
// foreign-tenant table is indistinguishable from a forbidden one here, so the
// handshake never leaks existence.
func handshakeTableError(err error) *errs.Error {
	if typed, ok := errs.As(err); ok {
		if typed.Status >= 400 && typed.Status < 500 {
			return errs.New(typed.Code, http.StatusForbidden, typed.Message)
		}
	}
	return errs.Internal(err)
}

// connectionLimit is the effective limit.collab_connections of a tenant.
func (s *Service) connectionLimit(tenantID string) int {
	if s.config == nil || s.config.Limits() == nil {
		return 500
	}
	return s.config.Limits().Connections(tenantID)
}

// errHandshakeConfig reports a channel that was mounted without its
// collaborators.
type handshakeConfigError struct{}

func (handshakeConfigError) Error() string { return "collab: service is not fully configured" }

func errHandshakeConfig() error { return handshakeConfigError{} }
