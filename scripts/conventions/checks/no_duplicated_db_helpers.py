"""Db error classification lives in the db package, not in per-slice helpers."""
from .. import runner

NAME = 'no-duplicated-db-helpers'
NAMES = (NAME,)


def run(ctx):
    runner.expect_none(NAME, r'func uniqueConstraint\(|func isNoRows\(', ctx.prod)
