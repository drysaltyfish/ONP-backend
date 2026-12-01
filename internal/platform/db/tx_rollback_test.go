package db_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/db"
	"github.com/bitnp/onp-backend/internal/testutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// backendPID reports the server-side identity of the connection the pool hands
// out. pgx marks a connection dead when a rollback fails ("rollback failed" →
// conn.die) and pgxpool destroys it on release, so the pid is the observable
// difference between "the pool kept its connection" and "the pool replaced it".
func backendPID(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var pid int
	if err := pool.QueryRow(context.Background(), "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatalf("read backend pid: %v", err)
	}
	return pid
}

// TestInTxKeepsTheConnectionWhenTheRequestContextExpires is the request-timeout
// case of the pool-connection finding: the transaction is open when the request
// context expires, so InTx rolls back on an already-cancelled context. pgx
// treats a rollback it cannot complete as "this connection is unusable",
// destroys it, and the pool loses one connection per timed-out request.
func TestInTxKeepsTheConnectionWhenTheRequestContextExpires(t *testing.T) {
	pool := testutil.Pool(t)
	before := backendPID(t, pool)

	ctx, cancel := context.WithCancel(context.Background())
	err := db.InTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
		// The request deadline fires while the transaction is open.
		cancel()
		return ctx.Err()
	})
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}

	if after := backendPID(t, pool); after != before {
		t.Fatalf("the rollback destroyed the pooled connection: backend %d → %d", before, after)
	}
	if err := db.InTx(context.Background(), pool, pgx.TxOptions{}, func(tx pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("the pool is unusable after a timed-out transaction: %v", err)
	}
}

// TestInTxSurvivesConcurrentTimeouts is the concurrent half: four requests
// expire at the same time, each holding a connection of a four-connection pool.
// A rollback that kills its connection empties the pool; one that uses a
// context of its own leaves the four connections reusable.
func TestInTxSurvivesConcurrentTimeouts(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(testutil.URL(t))
	if err != nil {
		t.Fatalf("parse database url: %v", err)
	}
	cfg.MaxConns = 4
	cfg.MinConns = 0
	ctx := context.Background()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)

	const requests = int32(4)
	entered := make(chan struct{}, requests)
	release := make(chan struct{})
	cancels := make([]context.CancelFunc, requests)
	errs := make([]error, requests)
	var wg sync.WaitGroup
	for i := int32(0); i < requests; i++ {
		reqCtx, cancel := context.WithCancel(ctx)
		cancels[i] = cancel
		wg.Add(1)
		go func(i int32) {
			defer wg.Done()
			errs[i] = db.InTx(reqCtx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
				entered <- struct{}{}
				<-release
				return reqCtx.Err()
			})
		}(i)
	}
	for i := int32(0); i < requests; i++ {
		<-entered
	}
	for i := range cancels {
		cancels[i]()
	}
	close(release)
	wg.Wait()
	for i, err := range errs {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("request %d error = %v, want context.Canceled", i, err)
		}
	}

	if total := pool.Stat().TotalConns(); total != requests {
		t.Fatalf("pool connections after %d timed-out transactions = %d, want %d", requests, total, requests)
	}
	if err := db.InTx(ctx, pool, pgx.TxOptions{}, func(tx pgx.Tx) error { return nil }); err != nil {
		t.Fatalf("the pool is unusable after the timeouts: %v", err)
	}
}
