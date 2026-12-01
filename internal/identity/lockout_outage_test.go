package identity_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// breakFailureWindow makes the lockout aggregate fail while keeping login
// attempt inserts working: the real table moves aside, a view over it raises on
// the created_at read, and an INSTEAD OF trigger forwards the inserts. This is
// the database-error shape of the lockout read, isolated from every other
// statement the login path runs.
func breakFailureWindow(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	statements := []string{
		"ALTER TABLE login_attempts RENAME TO login_attempts_base",
		`CREATE FUNCTION onp_lockout_outage(ts timestamptz) RETURNS timestamptz
			LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'lockout state unavailable'; END $$`,
		`CREATE VIEW login_attempts AS SELECT id, tenant_id, user_id, username, ip_hash,
			ua_hash, succeeded, onp_lockout_outage(created_at) AS created_at FROM login_attempts_base`,
		`CREATE FUNCTION onp_login_attempt_insert() RETURNS trigger LANGUAGE plpgsql AS
			$$ BEGIN INSERT INTO login_attempts_base
			(id, tenant_id, user_id, username, ip_hash, ua_hash, succeeded, created_at)
			VALUES (NEW.id, NEW.tenant_id, NEW.user_id, NEW.username, NEW.ip_hash,
			NEW.ua_hash, NEW.succeeded, NEW.created_at); RETURN NEW; END $$`,
		`CREATE TRIGGER login_attempts_insert INSTEAD OF INSERT ON login_attempts
			FOR EACH ROW EXECUTE FUNCTION onp_login_attempt_insert()`,
	}
	for _, statement := range statements {
		if _, err := pool.Exec(context.Background(), statement); err != nil {
			t.Fatalf("break the failure window: %v", err)
		}
	}
}

// The failure lockout is a security control, so its failure direction must be
// closed: when the failure window cannot be read (a database error, exactly the
// shape of a brute-force peak), the login is refused instead of proceeding as
// if the account were not locked.
func TestLoginRefusesWhenLockoutStateIsUnreadable(t *testing.T) {
	h := newHarness(t)
	platform := h.bootstrapPlatformAdmin()
	_, admin := h.tenantFixture(platform, "acme")
	h.createUser(admin, "alice", "alice@example.com", userPassword, nil)

	// Five credential failures lock the account.
	for i := 0; i < 5; i++ {
		if res := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": "wrong-password-1"}, ""); res.status != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d code = %s", i+1, res.status, res.code())
		}
	}
	if locked := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": userPassword}, ""); locked.status != http.StatusLocked {
		t.Fatalf("locked login = %d code = %s", locked.status, locked.code())
	}

	breakFailureWindow(t, h.pool)

	// The lock cannot be evaluated: the login must fail closed, not fall back to
	// "no lock" and let the correct password through.
	res := h.post("/v1/auth/login", map[string]any{"username": "alice", "password": userPassword}, "")
	if res.status != http.StatusInternalServerError {
		t.Fatalf("login with an unreadable lockout state = %d code = %s, want 500", res.status, res.code())
	}
	if token := res.str("access_token"); token != "" {
		t.Fatal("a session was issued while the lockout state was unreadable")
	}
}
