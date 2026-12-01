package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// maxRequestTimeoutSeconds is the ceiling of REQUEST_TIMEOUT_SECONDS. It is the
// same 1..300 second window configsvc enforces for request.timeout_seconds, so
// the process default and a tenant override cannot disagree about what "a
// request timeout" means. Without the ceiling one extra digit turns the
// middleware off: 2,592,000 is thirty days, indistinguishable from no deadline.
const maxRequestTimeoutSeconds = 300

// Config is the process configuration. Secrets and connection strings come
// from the environment only; operational values live in the database.
type Config struct {
	Addr              string
	DatabaseURL       string
	JWTSecret         []byte
	CursorSecret      []byte
	LogLevel          string
	RequestTimeout    time.Duration
	BootstrapUsername string
	BootstrapEmail    string
	BootstrapPassword string
	MaxBodyBytes      int64
	// ArtifactDir is the root of the job artifact store. It is the only
	// environment value a background worker needs, and it defaults to the
	// documented ./data/artifacts.
	ArtifactDir string
}

// Load reads and validates environment configuration.
func Load() (Config, error) {
	c := Config{
		Addr:              env("LISTEN_ADDR", ":8080"),
		DatabaseURL:       os.Getenv("DATABASE_URL"),
		JWTSecret:         []byte(os.Getenv("JWT_SECRET")),
		CursorSecret:      []byte(os.Getenv("CURSOR_SECRET")),
		LogLevel:          env("LOG_LEVEL", "info"),
		RequestTimeout:    30 * time.Second,
		BootstrapUsername: os.Getenv("BOOTSTRAP_ADMIN_USERNAME"),
		BootstrapEmail:    os.Getenv("BOOTSTRAP_ADMIN_EMAIL"),
		BootstrapPassword: os.Getenv("BOOTSTRAP_ADMIN_PASSWORD"),
		MaxBodyBytes:      1 << 20,
		ArtifactDir:       env("ARTIFACT_DIR", "./data/artifacts"),
	}
	if v := os.Getenv("REQUEST_TIMEOUT_SECONDS"); v != "" {
		// Atoi also rejects a value that does not fit in an int, so the bound
		// below is the only one needed: the multiplication can never overflow
		// time.Duration once n is at most 300.
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > maxRequestTimeoutSeconds {
			return Config{}, fmt.Errorf("REQUEST_TIMEOUT_SECONDS must be an integer between 1 and %d", maxRequestTimeoutSeconds)
		}
		c.RequestTimeout = time.Duration(n) * time.Second
	}
	var errs []string
	if c.DatabaseURL == "" {
		errs = append(errs, "DATABASE_URL is required")
	}
	if len(c.JWTSecret) < 32 {
		errs = append(errs, "JWT_SECRET must be at least 32 bytes")
	}
	if len(c.CursorSecret) < 32 {
		errs = append(errs, "CURSOR_SECRET must be at least 32 bytes")
	}
	if c.BootstrapUsername == "" || c.BootstrapPassword == "" {
		errs = append(errs, "BOOTSTRAP_ADMIN_USERNAME and BOOTSTRAP_ADMIN_PASSWORD are required")
	}
	if len(errs) > 0 {
		return Config{}, errors.New(strings.Join(errs, "; "))
	}
	if len(c.BootstrapPassword) < 12 {
		return Config{}, errors.New("BOOTSTRAP_ADMIN_PASSWORD must be at least 12 characters")
	}
	return c, nil
}

// ParseLogLevel maps the configured name to a slog-compatible level.
func ParseLogLevel(name string) (int, bool) {
	switch strings.ToLower(name) {
	case "debug":
		return -4, true
	case "info":
		return 0, true
	case "warn", "warning":
		return 4, true
	case "error":
		return 8, true
	default:
		return 0, false
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
