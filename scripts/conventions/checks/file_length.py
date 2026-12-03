"""One Go file may not grow past the mechanical red line."""
from .. import runner

NAME = 'file-length'
NAMES = (NAME,)

# One Go file may not exceed this many lines. 200-500 lines stays the review
# guidance; this is the mechanical red line that replaced "please keep files
# small" in review comments (spec D1.4 of the M2 presentation milestone).
MAX_GO_LINES = 1000


def run(ctx):
    """Fail when one Go file is longer than MAX_GO_LINES.

    A file that big hides its own seams: the reader cannot hold it, and the
    review never sees the middle. The check reports the longest file so the
    margin is visible before the limit is hit.
    """
    longest = (None, 0)
    oversized = []
    for path in runner.go_files():
        lines = len(path.read_text(encoding='utf-8').splitlines())
        if lines > longest[1]:
            longest = (path, lines)
        if lines > MAX_GO_LINES:
            oversized.append((path, lines, ''))
    if oversized:
        runner.fail(NAME, 'Go file longer than %d lines' % MAX_GO_LINES, oversized)
        return
    runner.ok(NAME, '(longest %d <= %d: %s)' % (
        longest[1], MAX_GO_LINES, runner.rel(longest[0]) if longest[0] else '-'))
