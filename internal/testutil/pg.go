package testutil

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/db"
	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	startOnce sync.Once
	startErr  error
	server    *embeddedpostgres.EmbeddedPostgres
	adminURL  string
	port      uint32
	baseDir   string
)

// Main starts one embedded PostgreSQL for the test binary and stops it after
// all tests finish. Every package that uses Pool should define:
//
//	func TestMain(m *testing.M) { testutil.Main(m) }
func Main(m *testing.M) {
	if err := Start(); err != nil {
		fmt.Fprintln(os.Stderr, "embedded postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	Stop()
	os.Exit(code)
}

// Start launches the shared embedded server.
func Start() error {
	startOnce.Do(func() {
		baseDir, startErr = os.MkdirTemp("", "onp-embedded-pg-")
		if startErr != nil {
			return
		}
		port, startErr = freePort()
		if startErr != nil {
			return
		}
		cfg := embeddedpostgres.DefaultConfig().
			Version(embeddedpostgres.V16).
			Port(port).
			Database("onp").
			Username("onp").
			Password("onp").
			RuntimePath(filepath.Join(baseDir, "runtime")).
			DataPath(filepath.Join(baseDir, "data")).
			StartTimeout(180 * time.Second).
			Logger(io.Discard)
		server = embeddedpostgres.NewDatabase(cfg)
		startErr = server.Start()
		if startErr != nil {
			return
		}
		adminURL = fmt.Sprintf("postgres://onp:onp@127.0.0.1:%d/onp?sslmode=disable", port)
	})
	return startErr
}

// Stop shuts down the embedded server and removes its data directory.
func Stop() {
	if server != nil {
		_ = server.Stop()
		server = nil
	}
	if baseDir != "" {
		_ = os.RemoveAll(baseDir)
	}
}

// Pool creates a fresh database, applies migrations and returns a pool. All
// state is dropped when the test finishes.
func Pool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	if err := Start(); err != nil {
		t.Fatalf("start embedded postgres: %v", err)
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect embedded postgres: %v", err)
	}
	defer admin.Close(ctx)
	name := "onp_test_" + strings.ToLower(strings.ReplaceAll(randomSuffix(), "-", ""))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	url := fmt.Sprintf("postgres://onp:onp@127.0.0.1:%d/%s?sslmode=disable", port, name)
	pool, err := db.Open(ctx, url)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		pool.Close()
		t.Fatalf("migrate test database: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		dropCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if admin2, err := pgx.Connect(dropCtx, adminURL); err == nil {
			_, _ = admin2.Exec(dropCtx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=$1", name)
			_, _ = admin2.Exec(dropCtx, "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize())
			_ = admin2.Close(dropCtx)
		}
	})
	return pool
}

// URL returns a database URL for a fresh database.
func URL(t testing.TB) string {
	t.Helper()
	pool := Pool(t)
	cfg := pool.Config().ConnConfig
	return fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", cfg.User, cfg.Password, cfg.Host, cfg.Port, cfg.Database)
}

func freePort() (uint32, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return uint32(l.Addr().(*net.TCPAddr).Port), nil
}

func randomSuffix() string {
	b := make([]byte, 6)
	_, _ = io.ReadFull(rand.Reader, b)
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, len(b))
	for i, v := range b {
		out[i] = alphabet[int(v)%len(alphabet)]
	}
	return string(out)
}
