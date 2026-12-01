#!/usr/bin/env python3
"""Mechanical convention gate for the ONP backend.

Every check here replaced a grep the team ran by hand during refactor-01..06.
Run it locally with `make conventions`; CI runs the same script.
"""
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
INTERNAL = ROOT / 'internal'
FAILURES = []


def production_files():
    return [p for p in INTERNAL.rglob('*.go') if not p.name.endswith('_test.go')]


def test_files():
    return [p for p in INTERNAL.rglob('*_test.go')]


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
        print('  %s:%d: %s' % (path.relative_to(ROOT), lineno, line))
    if len(items) > 12:
        print('  ... and %d more' % (len(items) - 12))


def expect_none(check, pattern, paths):
    found = hits(paths, pattern)
    if found:
        fail(check, 'forbidden pattern %r' % pattern, found)
    else:
        print('ok   %s' % check)


def expect_only(check, pattern, paths, allowed_prefix):
    found = hits(paths, pattern)
    outside = [h for h in found if not str(h[0].relative_to(ROOT)).replace('\\', '/').startswith(allowed_prefix)]
    if outside:
        fail(check, 'only allowed under %s/' % allowed_prefix, outside)
    else:
        print('ok   %s (%d hit(s) inside %s/)' % (check, len(found), allowed_prefix))


def main():
    prod = production_files()

    expect_none('no-service-fail', r'func \(s \*Service\) fail\(|s\.fail\(', prod)
    expect_none('no-ad-hoc-decoders', r'func decodeBody\(|func decodeQuery\(', prod)
    expect_none('no-legacy-pagination', r'pagination\.Parse\(|pagination\.Params', prod)
    expect_none('no-response-wrappers', r'type (pageResponse|appListResponse|tableListResponse|fieldListResponse|viewListResponse|usersResponse|rolesResponse) struct', prod)
    expect_none('no-duplicated-db-helpers', r'func uniqueConstraint\(|func isNoRows\(', prod)
    expect_none('no-service-mount', r'func \(s \*Service\) Mount\(|func \(s \*Service\) PublicPaths\(', prod)
    expect_none('no-audit-helpers', r'func \(s \*Service\) auditEvent|s\.audit\.Record\(', prod)
    expect_none('no-direct-defaults', r'clock\.System\{\}|idgen\.NewULID\(\)', prod)

    expect_only('path-param-helper', r'chi\.URLParam', prod, 'internal/platform/httpx')
    expect_only('single-db-querier', r'Querier interface', prod, 'internal/platform/db')
    expect_only('single-cursor-codec', r'hmac\.New', [p for p in prod if 'pagination' not in str(p)], 'internal/platform/pagination')

    all_files = prod + test_files()
    expect_only('test-auth-adapter', r'X-Test-Tenant', all_files, 'internal/testutil')

    internal_errors = hits(prod, r'errs\.Internal\(err\)')
    budgets = 19
    if len(internal_errors) > budgets:
        fail('errs-internal-budget', '%d occurrences of errs.Internal(err) exceed the whitelist budget of %d' % (len(internal_errors), budgets), internal_errors)
    else:
        print('ok   errs-internal-budget (errs.Internal(err): %d <= %d)' % (len(internal_errors), budgets))
    total_internal = hits(prod, r'errs\.Internal\(')
    print('info errs-internal-total (%d occurrences; ratchet at 29)' % len(total_internal))

    if FAILURES:
        print('FAILED %d convention check(s)' % len(FAILURES))
        return 1
    print('OK')
    return 0


if __name__ == '__main__':
    sys.exit(main())
