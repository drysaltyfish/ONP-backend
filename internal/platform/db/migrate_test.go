package db_test

import (
	"context"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/testutil"
)

func TestMain(m *testing.M) { testutil.Main(m) }

func TestMigrateAndReady(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	if err := db.Ready(ctx, pool); err != nil {
		t.Fatalf("ready: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("migrations not applied: %d", n)
	}
}
