package identity_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/ports"
	"github.com/jackc/pgx/v5"
)

// failingAudit is an AuditSink that always refuses its entry. It stands in for
// an audit outage during a business write.
type failingAudit struct{}

func (failingAudit) Record(context.Context, pgx.Tx, ports.AuditEvent) error {
	return errors.New("audit sink rejected the entry")
}

// A tenant write is refused and rolled back when its audit entry cannot be
// written: the tenant and its initial administrator must not exist without the
// audit row that explains them.
func TestTenantWriteRollsBackWhenAuditFails(t *testing.T) {
	h := newHarness(t)
	rootToken := h.bootstrapPlatformAdmin()
	bad := h.withSink(failingAudit{})

	res := bad.post("/v1/tenants", map[string]any{
		"name": "Acme", "admin_username": "acme-admin",
		"admin_email": "acme@example.com", "admin_password": tenantPassword,
	}, rootToken)
	if res.status != http.StatusInternalServerError || res.code() != "internal.error" {
		t.Fatalf("create tenant under audit outage: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if n := h.countRows("SELECT count(*) FROM tenants WHERE name=$1", "Acme"); n != 0 {
		t.Fatalf("tenant rows = %d, want 0: the write committed without its audit entry", n)
	}
	if n := h.countRows("SELECT count(*) FROM users WHERE username=$1", "acme-admin"); n != 0 {
		t.Fatalf("tenant admin rows = %d, want 0: the write committed without its audit entry", n)
	}
	if !bad.logged("audit append rejected") {
		t.Fatalf("audit outage was not reported in the log: %s", bad.logs.String())
	}
	if msg := res.message(); msg == "" || strings.Contains(msg, "audit") {
		t.Fatalf("error message = %q, want the generic envelope", msg)
	}
}

// A user write is refused and rolled back when its audit entry cannot be
// written.
func TestUserWriteRollsBackWhenAuditFails(t *testing.T) {
	h := newHarness(t)
	rootToken := h.bootstrapPlatformAdmin()
	h.createTenant(rootToken, "Acme", "acme-admin", "acme@example.com", tenantPassword)
	adminToken := h.login("acme-admin", tenantPassword)
	bad := h.withSink(failingAudit{})

	res := bad.post("/v1/users", map[string]any{
		"username": "bob", "email": "bob@example.com", "password": userPassword,
	}, adminToken)
	if res.status != http.StatusInternalServerError || res.code() != "internal.error" {
		t.Fatalf("create user under audit outage: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if n := h.countRows("SELECT count(*) FROM users WHERE username=$1", "bob"); n != 0 {
		t.Fatalf("user rows = %d, want 0: the write committed without its audit entry", n)
	}
}

// A group write is refused and rolled back when its audit entry cannot be
// written.
func TestGroupWriteRollsBackWhenAuditFails(t *testing.T) {
	h := newHarness(t)
	rootToken := h.bootstrapPlatformAdmin()
	h.createTenant(rootToken, "Acme", "acme-admin", "acme@example.com", tenantPassword)
	adminToken := h.login("acme-admin", tenantPassword)
	bad := h.withSink(failingAudit{})

	res := bad.post("/v1/groups", map[string]any{"name": "design"}, adminToken)
	if res.status != http.StatusInternalServerError || res.code() != "internal.error" {
		t.Fatalf("create group under audit outage: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if n := h.countRows("SELECT count(*) FROM groups WHERE name=$1", "design"); n != 0 {
		t.Fatalf("group rows = %d, want 0: the write committed without its audit entry", n)
	}
}

// A rejected login keeps its 401 even when the audit entry cannot be written.
// The attempt row is part of the same transaction, so an audit outage also
// rolls the attempt back: no business row may commit without its audit. The
// caller still sees the credential error, because an audit outage must not be
// observable through the login response or turn a 401 into a 500.
func TestLoginFailureStays401WhenAuditFails(t *testing.T) {
	h := newHarness(t)
	h.bootstrapPlatformAdmin()
	attempts := h.countRows("SELECT count(*) FROM login_attempts WHERE username=$1", "root")
	bad := h.withSink(failingAudit{})

	const wrongPassword = "definitely-wrong-1"
	res := bad.post("/v1/auth/login", map[string]any{"username": "root", "password": wrongPassword}, "")
	if res.status != http.StatusUnauthorized || res.code() != "auth.invalid_credentials" {
		t.Fatalf("failed login under audit outage: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if got := h.countRows("SELECT count(*) FROM login_attempts WHERE username=$1", "root"); got != attempts {
		t.Fatalf("login_attempts rows = %d, want %d: the attempt committed without its audit entry", got, attempts)
	}
	if strings.Contains(fmt.Sprint(res.body), wrongPassword) {
		t.Fatalf("response echoes the password: %v", res.body)
	}
	if !strings.Contains(bad.logs.String(), "audit append rejected") {
		t.Fatalf("audit outage was not reported in the log: %s", bad.logs.String())
	}
}

// A successful login is refused when its audit entry cannot be written: the
// session (attempt plus refresh family) is one transaction with the audit and
// rolls back whole.
func TestLoginSuccessRefusedWhenAuditFails(t *testing.T) {
	h := newHarness(t)
	h.bootstrapPlatformAdmin()
	rootID := h.userIDOf("root")
	attempts := h.countRows("SELECT count(*) FROM login_attempts WHERE username=$1", "root")
	tokens := h.countRows("SELECT count(*) FROM refresh_tokens WHERE user_id=$1", rootID)
	bad := h.withSink(failingAudit{})

	res := bad.post("/v1/auth/login", map[string]any{"username": "root", "password": platformPassword}, "")
	if res.status != http.StatusInternalServerError || res.code() != "internal.error" {
		t.Fatalf("login under audit outage: status=%d code=%q body=%v", res.status, res.code(), res.body)
	}
	if _, ok := res.body["access_token"]; ok {
		t.Fatalf("login issued a token it could not audit: %v", res.body)
	}
	if got := h.countRows("SELECT count(*) FROM login_attempts WHERE username=$1", "root"); got != attempts {
		t.Fatalf("login_attempts rows = %d, want %d: the attempt committed without its audit entry", got, attempts)
	}
	if got := h.countRows("SELECT count(*) FROM refresh_tokens WHERE user_id=$1", rootID); got != tokens {
		t.Fatalf("refresh_tokens rows = %d, want %d: a session was created without its audit entry", got, tokens)
	}
}
