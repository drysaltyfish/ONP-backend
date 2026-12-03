"""One Querier interface, owned by the db package."""
from .. import runner

NAME = 'single-db-querier'
NAMES = (NAME,)


def run(ctx):
    runner.expect_only(NAME, r'Querier interface', ctx.prod, 'internal/platform/db')
