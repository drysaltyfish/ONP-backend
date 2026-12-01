package httpx_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/httpx"
)

// upgradeHeaders sets the two headers gorilla/websocket requires before it
// treats a request as a real upgrade attempt.
func upgradeHeaders(r *http.Request) {
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
}

// TestTimeoutAppliesDespiteClientUpgradeHeader pins the rule that the request
// deadline is decided by the route, never by a client-controlled header: an
// ordinary request that merely claims to be a WebSocket upgrade is still cut
// off after the timeout window.
func TestTimeoutAppliesDespiteClientUpgradeHeader(t *testing.T) {
	const window = 20 * time.Millisecond
	seen := make(chan error, 1)
	h := httpx.Timeout(window)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			seen <- r.Context().Err()
		case <-time.After(time.Second):
			seen <- nil
		}
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/tables/t1/records/query", nil)
	upgradeHeaders(req)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if err := <-seen; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("request context error = %v, want context.DeadlineExceeded; "+
			"a client-supplied Upgrade header must not disable the request timeout", err)
	}
}

// TestTimeoutAppliesToCollabPathWithoutUpgrade pins the other half of the
// rule: the collaboration path is exempt only while it is really upgrading,
// so a plain request there still runs under the request deadline.
func TestTimeoutAppliesToCollabPathWithoutUpgrade(t *testing.T) {
	h := httpx.Timeout(time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Context().Deadline(); !ok {
			t.Fatal("request to /v1/collab without a WebSocket upgrade has no deadline")
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/collab", nil))
}

// TestTimeoutExemptsCollabWebSocketUpgrade keeps the real handshake working:
// the session outlives the request, so the upgrade must not carry a deadline.
func TestTimeoutExemptsCollabWebSocketUpgrade(t *testing.T) {
	h := httpx.Timeout(time.Second)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deadline, ok := r.Context().Deadline(); ok {
			t.Fatalf("collaboration WebSocket upgrade has a deadline %v; the session outlives the request", deadline)
		}
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/collab", nil)
	upgradeHeaders(req)
	h.ServeHTTP(httptest.NewRecorder(), req)
}
