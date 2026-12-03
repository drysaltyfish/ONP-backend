"""No slice keeps its own failure helper: one envelope, one constructor."""
from .. import runner

NAME = 'no-service-fail'
NAMES = (NAME,)


def run(ctx):
    runner.expect_none(NAME, r'func \(s \*Service\) fail\(|s\.fail\(', ctx.prod)
