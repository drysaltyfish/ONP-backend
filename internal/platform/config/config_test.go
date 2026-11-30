package config_test

import (
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/config"
)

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
