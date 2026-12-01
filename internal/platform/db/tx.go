package db

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// rollbackTimeout bounds the rollback of a transaction whose caller is gone.
// Rolling back is not part of the caller's work any more: it must complete (or
// give up) on its own clock so a wedged server cannot hold the request open.
const rollbackTimeout = 5 * time.Second

// InTx runs fn inside one transaction of pool and commits when fn returns nil.
// A zero-value opts selects the server default isolation level. Any error from
// fn, and any panic, rolls the transaction back; the panic is re-raised
// unchanged because the caller owns its handling and nothing is swallowed.
//
// The rollback runs on a context of its own (WithoutCancel + 5s), never on the
// caller's: pgx destroys a connection whose rollback fails, so handing it an
// already-cancelled request context would take one pool connection with every
// request timeout. A rollback that still fails is logged, because pgx has
// already marked the connection unusable and the log is the only evidence left.
func InTx(ctx context.Context, pool *pgxpool.Pool, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
	tx, err := pool.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		if err := tx.Rollback(rollbackCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			slog.Default().WarnContext(rollbackCtx, "transaction rollback failed", "error", err)
		}
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	committed = true
	return nil
}
