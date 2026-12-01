package config_test

import (
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/config"
)

// validEnv sets the environment every Load call needs, so a test can vary one
// value without repeating the required secrets.
func validEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("JWT_SECRET", "01234567890123456789012345678901")
	t.Setenv("CURSOR_SECRET", "01234567890123456789012345678901")
	t.Setenv("BOOTSTRAP_ADMIN_USERNAME", "admin")
	t.Setenv("BOOTSTRAP_ADMIN_PASSWORD", "123456789012")
}

func TestLoadValidatesSecrets(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("JWT_SECRET", "short")
	t.Setenv("CURSOR_SECRET", "short")
	t.Setenv("BOOTSTRAP_ADMIN_USERNAME", "admin")
	t.Setenv("BOOTSTRAP_ADMIN_PASSWORD", "123456789012")
	if _, err := config.Load(); err == nil {
		t.Fatal("expected secret validation error")
	}
}

func TestLoadDefaults(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("JWT_SECRET", "01234567890123456789012345678901")
	t.Setenv("CURSOR_SECRET", "01234567890123456789012345678901")
	t.Setenv("BOOTSTRAP_ADMIN_USERNAME", "admin")
	t.Setenv("BOOTSTRAP_ADMIN_PASSWORD", "123456789012")
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.MaxBodyBytes != 1<<20 {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if lvl, ok := config.ParseLogLevel("debug"); !ok || lvl != -4 {
		t.Fatalf("level = %d %v", lvl, ok)
	}
}

// TestLoadRejectsRequestTimeoutAboveTheCeiling keeps the request timeout inside
// the same 1..300 second window configsvc enforces for request.timeout_seconds.
// Without the ceiling one extra digit turns the middleware off: 2,592,000
// seconds is thirty days, which is indistinguishable from no deadline at all.
func TestLoadRejectsRequestTimeoutAboveTheCeiling(t *testing.T) {
	for _, value := range []string{"301", "3600", "2592000"} {
		t.Run(value, func(t *testing.T) {
			validEnv(t)
			t.Setenv("REQUEST_TIMEOUT_SECONDS", value)
			if _, err := config.Load(); err == nil {
				t.Fatalf("REQUEST_TIMEOUT_SECONDS=%s was accepted, want a validation error", value)
			}
		})
	}
}

// TestLoadAcceptsRequestTimeoutAtTheCeiling is the other half of the bound: the
// documented maximum must still load, so the check cannot be tightened by
// accident into a rejection of the largest legal value.
func TestLoadAcceptsRequestTimeoutAtTheCeiling(t *testing.T) {
	validEnv(t)
	t.Setenv("REQUEST_TIMEOUT_SECONDS", "300")
	c, err := config.Load()
	if err != nil {
		t.Fatalf("REQUEST_TIMEOUT_SECONDS=300: %v", err)
	}
	if c.RequestTimeout != 300*time.Second {
		t.Fatalf("request timeout = %v, want 5m0s", c.RequestTimeout)
	}
}
