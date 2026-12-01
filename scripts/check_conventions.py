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

# One Go file may not exceed this many lines. 200-500 lines stays the review
# guidance; this is the mechanical red line that replaced "please keep files
# small" in review comments (spec D1.4 of the M2 presentation milestone).
MAX_GO_LINES = 1000


def go_files():
    """Every Go file the gate measures: production, tests and tooling."""
    roots = [INTERNAL, ROOT / 'cmd', ROOT / 'scripts']
    return [p for root in roots if root.is_dir() for p in root.rglob('*.go')]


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


REQUIRED_DOCS = [
    'README.md',
    'ARCHITECTURE.md',
    'CONTRIBUTING.md',
    'CHANGELOG.md',
    'SECURITY.md',
    'FEATURES.md',
    'GLOSSARY.md',
    'docs/api/overview.md',
    'docs/api/openapi.yaml',
    'docs/deployment.md',
    'docs/agents/documentation.md',
]

README_SECTIONS = [
    '## 为什么',
    '## 核心能力',
    '## 快速开始',
    '## 配置',
    '## 已知限制',
    '## 文档导航',
    '## License',
]

LINK_CHECKED_DOCS = [
    'README.md',
    'ARCHITECTURE.md',
    'CONTRIBUTING.md',
    'SECURITY.md',
    'CHANGELOG.md',
    'docs/deployment.md',
    'docs/api/overview.md',
    'docs/agents/documentation.md',
]


def check_file_length():
    """Fail when one Go file is longer than MAX_GO_LINES.

    A file that big hides its own seams: the reader cannot hold it, and the
    review never sees the middle. The check reports the longest file so the
    margin is visible before the limit is hit.
    """
    longest = (None, 0)
    oversized = []
    for path in go_files():
        lines = len(path.read_text(encoding='utf-8').splitlines())
        if lines > longest[1]:
            longest = (path, lines)
        if lines > MAX_GO_LINES:
            oversized.append((path, lines, ''))
    if oversized:
        fail('file-length', 'Go file longer than %d lines' % MAX_GO_LINES, oversized)
        return
    print('ok   file-length (longest %d <= %d: %s)' % (
        longest[1], MAX_GO_LINES, longest[0].relative_to(ROOT) if longest[0] else '-'))


def check_docs():
    missing = [p for p in REQUIRED_DOCS if not (ROOT / p).is_file()]
    if missing:
        fail('docs-required', 'missing required documents', [(ROOT / p, 0, '') for p in missing])
    else:
        print('ok   docs-required')

    readme_path = ROOT / 'README.md'
    lines = readme_path.read_text(encoding='utf-8').splitlines()
    if len(lines) > 260:
        fail('readme-length', 'README has %d lines (limit 260)' % len(lines), [(readme_path, len(lines), '')])
    else:
        print('ok   readme-length (%d <= 260)' % len(lines))

    positions = []
    for heading in README_SECTIONS:
        idx = next((i for i, line in enumerate(lines) if line.strip().startswith(heading)), -1)
        positions.append((heading, idx))
    absent = [h for h, i in positions if i < 0]
    if absent:
        fail('readme-sections', 'README is missing sections: ' + ', '.join(absent), [])
    elif [i for _, i in positions] != sorted(i for _, i in positions):
        fail('readme-sections', 'README sections are out of the documented order', [])
    elif positions[-1][0] != '## License':
        fail('readme-sections', 'README must end with the License section', [])
    elif any(line.strip().startswith('## ') for line in lines[positions[-1][1] + 1:]):
        fail('readme-sections', 'License must be the last section', [])
    else:
        print('ok   readme-sections')

    broken = []
    for rel in LINK_CHECKED_DOCS:
        path = ROOT / rel
        if not path.is_file():
            continue
        text = path.read_text(encoding='utf-8')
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
        fail('docs-links', 'broken relative links', broken)
    else:
        print('ok   docs-links')


def main():
    check_docs()
    check_file_length()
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
    # M2 raises the budget once (spec D11): the job framework adds the
    # filesystem classification of the artifact store.
    budgets = 21
    if len(internal_errors) > budgets:
        fail('errs-internal-budget', '%d occurrences of errs.Internal(err) exceed the whitelist budget of %d' % (len(internal_errors), budgets), internal_errors)
    else:
        print('ok   errs-internal-budget (errs.Internal(err): %d <= %d)' % (len(internal_errors), budgets))
    total_internal = hits(prod, r'errs\.Internal\(')
    # Informational only: the enforced budget above is the ratchet. The total
    # moves with every slice that adds a filesystem/codec/port classification.
    print('info errs-internal-total (%d occurrences; not enforced)' % len(total_internal))

    if FAILURES:
        print('FAILED %d convention check(s)' % len(FAILURES))
        return 1
    print('OK')
    return 0


if __name__ == '__main__':
    sys.exit(main())
