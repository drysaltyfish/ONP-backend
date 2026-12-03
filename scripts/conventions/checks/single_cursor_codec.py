"""Only the pagination package may mint a cursor."""
from .. import runner

NAME = 'single-cursor-codec'
NAMES = (NAME,)


def run(ctx):
    # The old filter excluded any path containing "pagination", so a file
    # printed/pagination_test.go counted as the package too.
    runner.expect_only(
        NAME, r'hmac\.New',
        [p for p in ctx.prod if not runner.under(p, 'internal/platform/pagination/')],
        'internal/platform/pagination')
