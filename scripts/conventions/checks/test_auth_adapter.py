"""The X-Test-Tenant shortcut exists only in the test harness."""
from .. import runner

NAME = 'test-auth-adapter'
NAMES = (NAME,)


def run(ctx):
    runner.expect_only(NAME, r'X-Test-Tenant', ctx.all_files, 'internal/testutil')
