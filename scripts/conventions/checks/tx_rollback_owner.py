"""Rolling a transaction back is db.InTx's job, not the caller's."""
from .. import runner

NAME = 'tx-rollback-owner'
NAMES = (NAME,)

# Rolling back is db.InTx's job (and migrate.go's, for DDL). A caller that
# writes its own tx.Rollback decides the transaction's fate in two places.
TX_ROLLBACK = r'\btx\.Rollback\('


def run(ctx):
    runner.expect_only(NAME, TX_ROLLBACK, ctx.prod, 'internal/platform/db')
