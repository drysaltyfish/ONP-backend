"""Pagination is pagination.Form + pagination.Page, not the pre-refactor names."""
from .. import runner

NAME = 'no-legacy-pagination'
NAMES = (NAME,)


def run(ctx):
    runner.expect_none(NAME, r'pagination\.Parse\(|pagination\.Params', ctx.prod)
