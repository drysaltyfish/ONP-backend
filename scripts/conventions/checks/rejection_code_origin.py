"""The field/row rejection codes are minted in policy alone."""
from .. import runner

NAME = 'rejection-code-origin'
NAMES = (NAME,)


def run(ctx):
    runner.expect_only(
        NAME, r'errs\.(?:Forbidden|New)\("(?:field\.forbidden|perm\.row_forbidden)"',
        ctx.prod, 'internal/policy')
