"""README stays a front door, not a second architecture document."""
from .. import runner

NAME = 'readme-length'
NAMES = (NAME,)

README_MAX_LINES = 260


def run(ctx):
    path = runner.ROOT / 'README.md'
    lines = path.read_text(encoding='utf-8').splitlines()
    count = len(lines)
    if count > README_MAX_LINES:
        runner.fail(NAME, 'README has %d lines (limit %d)' % (count, README_MAX_LINES),
                    [(path, count, '')])
        return
    runner.ok(NAME, '(%d <= %d)' % (count, README_MAX_LINES))
