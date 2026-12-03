"""Routes are mounted by the server assembly, not by each service."""
from .. import runner

NAME = 'no-service-mount'
NAMES = (NAME,)


def run(ctx):
    runner.expect_none(NAME, r'func \(s \*Service\) Mount\(|func \(s \*Service\) PublicPaths\(',
                       ctx.prod)
