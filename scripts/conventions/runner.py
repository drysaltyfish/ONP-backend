#!/usr/bin/env python3
"""Shared machinery for the convention checks.

A check lives in scripts/conventions/checks/<name>.py and exposes `run(ctx)`
plus `NAMES`. scripts/conventions/registry.py lists the checks in the order
they run. Everything common lives here: which files the gate measures, how a
hit becomes a report line, and how the failure count is accumulated.

The split is retro 2026-12-02-refactor-07 section 11.3: three tickets rewrote the
whole 489-line script at once and two of them collided. Adding a convention is
now adding a file, and a ticket that adds a check does not touch any other check.
"""
import re
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]

# Every check that fails appends its name here; main() prints the total.
FAILURES = []

# Every root that ships Go code. scripts/ is a real package (the gates run as
# `go run ./scripts/...`), so it is held to the same conventions as cmd/.
GO_ROOTS = (ROOT / 'internal', ROOT / 'cmd', ROOT / 'scripts')


class Budgets:
    """The frozen ratchet values, passed in by scripts/check_conventions.py.

    They live in the entry point rather than here because
    scripts/check_ratchets.py reads them from that file by name; the runner
    only carries them to the checks that measure against them.
    """

    def __init__(self, internal_total, invented_cause, db_one_value_free):
        self.internal_total = internal_total
        self.invented_cause = invented_cause
        self.db_one_value_free = db_one_value_free


class Context:
    """What one check may read: the measured file sets and the frozen budgets."""

    def __init__(self, prod, tests, budgets):
        self.prod = prod
        self.tests = tests
        self.all_files = prod + tests
        self.budgets = budgets


def go_files():
    """Every Go file the gate measures: production, tests and tooling."""
    return [p for root in GO_ROOTS if root.is_dir() for p in root.rglob('*.go')]


def production_files():
    """Every non-test Go file: internal, cmd and scripts.

    The earlier version only walked internal/, so cmd/onp and the gate scripts
    themselves were exempt from every rule below.
    """
    return [p for root in GO_ROOTS if root.is_dir() for p in root.rglob('*.go')
            if not p.name.endswith('_test.go')]


def test_files():
    return [p for root in GO_ROOTS if root.is_dir() for p in root.rglob('*_test.go')]


def rel(path):
    return str(path.relative_to(ROOT)).replace('\\', '/')


def under(path, prefix):
    return rel(path).startswith(prefix)


def hits(paths, pattern):
    rx = re.compile(pattern)
    found = []
    for path in paths:
        for lineno, line in enumerate(path.read_text(encoding='utf-8').splitlines(), 1):
            if rx.search(line):
                found.append((path, lineno, line.strip()))
    return found


def fail(check, message, items):
    FAILURES.append(check)
    print('FAIL %s: %s' % (check, message))
    for path, lineno, line in items[:12]:
        print('  %s:%d: %s' % (rel(path), lineno, line))
    if len(items) > 12:
        print('  ... and %d more' % (len(items) - 12))


def ok(name, detail=''):
    print('ok   %s%s' % (name, ' ' + detail if detail else ''))


def expect_none(check, pattern, paths):
    found = hits(paths, pattern)
    if found:
        fail(check, 'forbidden pattern %r' % pattern, found)
    else:
        ok(check)


def expect_only(check, pattern, paths, allowed_prefix):
    found = hits(paths, pattern)
    outside = [h for h in found if not under(h[0], allowed_prefix)]
    if outside:
        fail(check, 'only allowed under %s/' % allowed_prefix, outside)
    else:
        ok(check, '(%d hit(s) inside %s/)' % (len(found), allowed_prefix))


def main(budgets, registry):
    """Run every registered check in order; 0 green, 1 red, 2 registry error."""
    del FAILURES[:]
    context = Context(production_files(), test_files(), budgets)
    seen = set()
    for module in registry:
        for name in module.NAMES:
            if name in seen:
                print('convention gate: duplicate check name %r in %s'
                      % (name, module.__name__))
                return 2
            seen.add(name)
        module.run(context)
    if FAILURES:
        print('FAILED %d convention check(s)' % len(FAILURES))
        return 1
    print('OK')
    return 0
