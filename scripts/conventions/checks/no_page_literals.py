"""A page is built by pagination's constructors, never as a struct literal."""
from .. import runner

NAME = 'no-page-literals'
NAMES = (NAME,)

# A pagination.Page is produced by pagination's constructors; a slice that
# writes the struct literal hand-rolls the envelope (the memory-pagination
# finding). The zero value on an error return is allowed: it carries no page.
PAGE_LITERAL = (
    r'pagination\.Page\[[^\]]*\]\{[^}\s]',
    r'pagination\.Page\[[^\]]*\]\{\s*$',
)


def run(ctx):
    for pattern in PAGE_LITERAL:
        found = runner.hits(ctx.prod, pattern)
        if found:
            runner.fail(NAME,
                        'pagination.Page literal; build pages through pagination constructors',
                        found)
            break
    else:
        runner.ok(NAME)
