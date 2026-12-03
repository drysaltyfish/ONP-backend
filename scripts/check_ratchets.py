#!/usr/bin/env python3
"""Ratchet guard: the frozen baselines may only go down.

Every gate budget in this repository is a ratchet: it records the measured
value at the last freeze and may only shrink, so a ticket cannot buy a green
build by raising the number it was supposed to lower. Until M2-20a nothing
enforced that: scripts/harnessmetrics and scripts/check_conventions.py both
compared against a constant any commit could edit freely, and the
construction-seam baseline was raised back four times during refactor-07
(retro 2026-12-02-refactor-07, section 11.2).

This script compares the working tree (the candidate commit) with its parent
commit (git show <parent>:<file>) for each guarded constant and fails when the
candidate is larger. Equal is allowed: a freeze that lands on the measured
value is the normal case, and that commit is then protected against the next
raise.

A readable parent is required. A shallow clone, a root commit or a corrupted
object store makes the comparison impossible, and an impossible comparison is
reported as an error rather than as a pass.

Run it locally as the second half of "make conventions"
(py scripts/check_ratchets.py on Windows, where make is absent); CI runs the
same script.
"""
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]

# (file, constant) pairs. The file ships in this repository; the constant is the
# number that records the last measured value.
RATCHETS = (
    ('scripts/harnessmetrics/main.go', 'supportBaseline'),
    ('scripts/harnessmetrics/main.go', 'ctorExemptBaseline'),
    ('scripts/check_conventions.py', 'INTERNAL_TOTAL_BUDGET'),
    ('scripts/check_conventions.py', 'INVENTED_INTERNAL_CAUSE_BUDGET'),
    ('scripts/check_conventions.py', 'DB_ONE_VALUE_FREE_BUDGET'),
)

# A Go constant may carry a type ("const x int = 3"); a Python assignment may
# carry a trailing comment. Both spellings are accepted; anything else is a
# missing ratchet, because a guard that cannot read the number must not pass.
VALUE = re.compile(
    r'^[ \t]*(?P<name>[A-Za-z_][A-Za-z0-9_]*)[ \t]*(?:int)?[ \t]*=[ \t]*'
    r'(?P<value>\d+)[ \t]*(?:#.*)?$',
    re.MULTILINE)


def read_value(text, name):
    """Return the integer assigned to name, or None when it is absent."""
    for match in VALUE.finditer(text):
        if match.group('name') == name:
            return int(match.group('value'))
    return None


def error(message):
    """Report an environment problem: the guard could not run, not a raise."""
    print('ERROR ' + message, file=sys.stderr)
    return 2


def git(*args):
    """Run one git command in the repository root and return its stdout."""
    return subprocess.run(('git',) + args, cwd=ROOT, check=True,
                          capture_output=True, text=True).stdout


def requires(condition, message):
    """Exit with the error status when the guard cannot trust its inputs."""
    if not condition:
        raise SystemExit(error(message))


def parent_commit(base):
    """Resolve the commit the candidate is compared against."""
    if base is None:
        try:
            return git('rev-parse', '--verify', '--quiet', 'HEAD^1').strip()
        except subprocess.CalledProcessError:
            raise SystemExit(error(
                'the parent commit of HEAD is not readable (root commit, shallow '
                'clone or missing object); refusing to compare against nothing. '
                'Use --base <rev> to name the comparison commit, or fetch the '
                'parent history (CI needs fetch-depth: 2).'))
    try:
        return git('rev-parse', '--verify', '--quiet', base + '^{commit}').strip()
    except subprocess.CalledProcessError:
        raise SystemExit(error('--base %r is not a commit readable from here' % base))


def main(argv):
    base = None
    if len(argv) == 2 and argv[0] == '--base':
        base = argv[1]
    elif argv:
        raise SystemExit(error('usage: check_ratchets.py [--base <rev>]'))

    parent = parent_commit(base)
    head = git('rev-parse', '--short', 'HEAD').strip()
    print('ratchet guard: %s -> working tree (parent %s)' % (head, parent[:12]))

    failures = []
    for path, name in RATCHETS:
        try:
            before_text = git('show', '%s:%s' % (parent, path))
        except subprocess.CalledProcessError:
            raise SystemExit(error(
                'cannot read %s at %s; the comparison needs that file in the '
                'parent commit' % (path, parent[:12])))
        before = read_value(before_text, name)
        requires(before is not None,
                 '%s: %s not found in the parent commit' % (path, name))

        candidate = ROOT / path
        requires(candidate.is_file(), '%s: file missing from the working tree' % path)
        after = read_value(candidate.read_text(encoding='utf-8'), name)
        requires(after is not None,
                 '%s: %s is gone; a removed ratchet is not a lower ratchet' % (path, name))

        if after > before:
            failures.append((path, name, before, after))
            print('FAIL %-28s %s: %d -> %d (a ratchet may only go down)' % (
                name, path, before, after))
        else:
            print('ok   %-28s %s: %d <= %d' % (name, path, after, before))

    if failures:
        print('FAILED %d ratchet(s) raised' % len(failures))
        print('A baseline records the last measured value: lower it in the same '
              'commit that removes the code, never raise it to make a change pass.')
        return 1
    print('OK')
    return 0


if __name__ == '__main__':
    sys.exit(main(sys.argv[1:]))
