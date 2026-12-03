"""A list response is pagination.Page[T], not a per-slice wrapper struct."""
from .. import runner

NAME = 'no-response-wrappers'
NAMES = (NAME,)


def run(ctx):
    runner.expect_none(
        NAME,
        r'type (pageResponse|appListResponse|tableListResponse|fieldListResponse|viewListResponse|usersResponse|rolesResponse) struct',
        ctx.prod)
