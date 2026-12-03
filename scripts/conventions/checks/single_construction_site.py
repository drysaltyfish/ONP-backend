"""One test file assembles one slice once, unless a seam says why."""
import re

from .. import runner

NAME = 'single-construction-site'
NAMES = (NAME,)

# Slice constructors: a second assembly of the same slice in the same test file
# is the duplicated-assembly pattern harnessmetrics measures globally.
CTOR = re.compile(r'\b(audit|configsvc|policy|data|records|query|views|collab|identity|jobs|io)\.New\(')


def run(ctx):
    per_file_kind = {}
    problems = []
    for path in ctx.tests:
        lines = path.read_text(encoding='utf-8').splitlines()
        for lineno, line in enumerate(lines, 1):
            match = CTOR.search(line)
            if not match:
                continue
            annotated = any('// seam:' in lines[i]
                            for i in (lineno - 1, lineno - 2) if 0 <= i < len(lines))
            per_file_kind.setdefault((runner.rel(path), match.group(1)), []).append(
                (path, lineno, line.strip(), annotated))
    for (_file, _kind), sites in per_file_kind.items():
        if len(sites) < 2:
            continue
        problems.extend((path, lineno, line) for path, lineno, line, ok in sites if not ok)
    if problems:
        runner.fail(NAME,
                    'the same slice is assembled more than once in one test file; '
                    'every extra site needs a // seam: reason (the shared Stack cannot express it)',
                    problems)
        return
    runner.ok(NAME, '(%d file/kind site(s), no duplicate without a reason)'
              % sum(1 for sites in per_file_kind.values() if len(sites) > 1))
