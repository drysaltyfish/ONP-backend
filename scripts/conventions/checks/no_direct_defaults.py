"""Clock and id generation are injected, never constructed at the call site."""
from .. import runner

NAME = 'no-direct-defaults'
NAMES = (NAME,)


def run(ctx):
    runner.expect_none(NAME, r'clock\.System\{\}|idgen\.NewULID\(\)', ctx.prod)
