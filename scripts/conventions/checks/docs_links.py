"""Every Markdown file's relative links resolve."""
import re

from .. import runner

NAME = 'docs-links'
NAMES = (NAME,)


def doc_files():
    """Every Markdown file whose relative links must resolve.

    The old allow-list named eight files; the other forty-nine were never
    checked, so a moved document could break links indefinitely.
    """
    skip = {'.git', 'node_modules', '.scratch', 'vendor'}
    return sorted(p for p in runner.ROOT.rglob('*.md') if not (set(p.parts) & skip))


def run(ctx):
    broken = []
    checked = 0
    for path in doc_files():
        checked += 1
        text = path.read_text(encoding='utf-8')
        # Code is not a link target: a Go signature such as
        # `pagination.Slice[T](items, Form)` contains ]( in an inline span, and
        # fenced examples contain them too. Strip both before scanning.
        text = re.sub(r'```.*?```', '', text, flags=re.S)
        text = re.sub(r'`[^`]*`', '', text)
        for match in re.finditer(r'\]\(([^)\s]+)', text):
            target = match.group(1)
            if target.startswith(('http://', 'https://', 'mailto:', '#')):
                continue
            target = target.split('#', 1)[0]
            if not target:
                continue
            if not (path.parent / target).resolve().exists():
                broken.append((path, 0, target))
    if broken:
        runner.fail(NAME, 'broken relative links', broken)
    else:
        runner.ok(NAME, '(%d markdown file(s))' % checked)
