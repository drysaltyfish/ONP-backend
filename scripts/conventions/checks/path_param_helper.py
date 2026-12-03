"""Only httpx reads a path parameter."""
from .. import runner

NAME = 'path-param-helper'
NAMES = (NAME,)


def run(ctx):
    runner.expect_only(NAME, r'chi\.URLParam', ctx.prod, 'internal/platform/httpx')
