#!/usr/bin/env python3
"""Mechanical convention gate for the ONP backend.

Every check here replaced a grep the team ran by hand during refactor-01..06.
Run it locally with `make conventions`; CI runs the same script.

The checks fall into two families:

* spelling checks (`no-service-fail`, `no-legacy-pagination`, …): a named
  identifier must not reappear. They are still grep, but the name is the
  convention, so a rename is a review decision, not an accident.
* structural checks (`no-bare-handlers`, `no-page-literals`,
  `tx-rollback-owner`, `single-construction-site`): a shape is forbidden
  regardless of the names involved. These catch the defect when a slice invents
  a new name for it, which is how the earlier review findings were missed.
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

# Every root that ships Go code. scripts/ is a real package (the gates run as
# `go run ./scripts/...`), so it is held to the same conventions as cmd/.
GO_ROOTS = (INTERNAL, ROOT / 'cmd', ROOT / 'scripts')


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


def expect_none(check, pattern, paths):
    found = hits(paths, pattern)
    if found:
        fail(check, 'forbidden pattern %r' % pattern, found)
    else:
        print('ok   %s' % check)


def expect_only(check, pattern, paths, allowed_prefix):
    found = hits(paths, pattern)
    outside = [h for h in found if not under(h[0], allowed_prefix)]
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


def doc_files():
    """Every Markdown file whose relative links must resolve.

    The old allow-list named eight files; the other forty-nine were never
    checked, so a moved document could break links indefinitely.
    """
    skip = {'.git', 'node_modules', '.scratch', 'vendor'}
    return sorted(p for p in ROOT.rglob('*.md') if not (set(p.parts) & skip))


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
        longest[1], MAX_GO_LINES, rel(longest[0]) if longest[0] else '-'))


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
        fail('docs-links', 'broken relative links', broken)
    else:
        print('ok   docs-links (%d markdown file(s))' % checked)


# http.HandlerFunc literals are the middleware adapter's business. A slice that
# builds one has bypassed httpx.Endpoint: no typed decode, no error rendering,
# no pagination/If-Match envelope. Middleware files are the documented exception
# (they wrap handlers instead of being handlers).
BARE_HANDLER = r'http\.HandlerFunc\(func'
BARE_HANDLER_ALLOWED = (
    'internal/platform/httpx/',
    'internal/platform/server/',
    'internal/platform/idempotency/',
    'internal/testutil/',
    'internal/configsvc/ratelimit.go',
)

# A pagination.Page is produced by pagination's constructors; a slice that
# writes the struct literal hand-rolls the envelope (the memory-pagination
# finding). The zero value on an error return is allowed: it carries no page.
PAGE_LITERAL = (
    r'pagination\.Page\[[^\]]*\]\{[^}\s]',
    r'pagination\.Page\[[^\]]*\]\{\s*$',
)

# Rolling back is db.InTx's job (and migrate.go's, for DDL). A caller that
# writes its own tx.Rollback decides the transaction's fate in two places.
TX_ROLLBACK = r'\btx\.Rollback\('

# Slice constructors: a second assembly of the same slice in the same test file
# is the duplicated-assembly pattern harnessmetrics measures globally.
CTOR = re.compile(r'\b(audit|configsvc|policy|data|records|query|views|collab|identity|jobs|io)\.New\(')


def check_structural(prod, tests):
    found = hits(prod, BARE_HANDLER)
    outside = [h for h in found if not any(under(h[0], prefix) for prefix in BARE_HANDLER_ALLOWED)]
    if outside:
        fail('no-bare-handlers',
             'http.HandlerFunc literal outside the middleware allow-list; use httpx.Endpoint',
             outside)
    else:
        print('ok   no-bare-handlers (%d allowed hit(s))' % len(found))

    for pattern in PAGE_LITERAL:
        found = hits(prod, pattern)
        if found:
            fail('no-page-literals',
                 'pagination.Page literal; build pages through pagination constructors',
                 found)
            break
    else:
        print('ok   no-page-literals')

    expect_only('tx-rollback-owner', TX_ROLLBACK, prod, 'internal/platform/db')

    per_file_kind = {}
    problems = []
    for path in tests:
        lines = path.read_text(encoding='utf-8').splitlines()
        for lineno, line in enumerate(lines, 1):
            match = CTOR.search(line)
            if not match:
                continue
            annotated = any('// seam:' in lines[i]
                            for i in (lineno - 1, lineno - 2) if 0 <= i < len(lines))
            per_file_kind.setdefault((rel(path), match.group(1)), []).append(
                (path, lineno, line.strip(), annotated))
    for (_file, _kind), sites in per_file_kind.items():
        if len(sites) < 2:
            continue
        problems.extend((path, lineno, line) for path, lineno, line, ok in sites if not ok)
    if problems:
        fail('single-construction-site',
             'the same slice is assembled more than once in one test file; '
             'every extra site needs a // seam: reason (the shared Stack cannot express it)',
             problems)
    else:
        print('ok   single-construction-site (%d file/kind site(s), no duplicate without a reason)'
              % sum(1 for sites in per_file_kind.values() if len(sites) > 1))



# --- pagination shapes -----------------------------------------------------
# pagination owns both shapes of a paginated list: Form on the way in and
# Page[T] on the way out. Before refactor-07 every slice kept its own copy (four
# PageParams, audit.Page, audit.AlertPage) and the name enumeration above could
# not see a fifth one under a new name. These checks are structural: they read
# the declarations instead of a fixed list of names.

def struct_blocks(paths):
    """Yield (path, line number, type name, body lines) per `type X struct {`."""
    for path in paths:
        lines = path.read_text(encoding='utf-8').splitlines()
        index = 0
        while index < len(lines):
            opened = re.match(r'^type (\w+) struct \{\s*$', lines[index])
            if not opened:
                index += 1
                continue
            start = index
            body = []
            index += 1
            while index < len(lines) and not lines[index].startswith('}'):
                body.append(lines[index])
                index += 1
            index += 1
            yield path, start + 1, opened.group(1), body


def carries(tags, wire_name):
    return re.search(r'`json:"' + wire_name + r'(?:,[^"]*)?"`', tags) is not None


def check_pagination_shapes(prod):
    """Fail when a package declares its own paging request or response shape.

    A duplicate is found by shape, not by name: the gate that enumerated
    wrapper names let a new copy through, so the response check looks for the
    envelope's three wire members (items, total, next_cursor) under any type
    name, and the request check refuses the PageParams name outright.
    """
    forms = []
    envelopes = []
    for path, lineno, name, body in struct_blocks(prod):
        relative = rel(path)
        if relative.startswith('internal/platform/pagination/'):
            continue
        if name == 'PageParams':
            forms.append((path, lineno, 'type PageParams struct'))
            continue
        tags = '\n'.join(body)
        if carries(tags, 'items') and carries(tags, 'total') and carries(tags, 'next_cursor'):
            envelopes.append((path, lineno, 'type %s struct' % name))
    if forms:
        fail('no-pagination-form-copies',
             'services take pagination.Form; no package may declare PageParams', forms)
    else:
        print('ok   no-pagination-form-copies')
    if envelopes:
        fail('no-pagination-envelope-copies',
             'services return pagination.Page[T]; no package may declare the envelope again', envelopes)
    else:
        print('ok   no-pagination-envelope-copies')

def main():
    check_docs()
    check_file_length()
    prod = production_files()
    tests = test_files()

    expect_none('no-service-fail', r'func \(s \*Service\) fail\(|s\.fail\(', prod)
    expect_none('no-ad-hoc-decoders', r'func decodeBody\(|func decodeQuery\(', prod)
    expect_none('no-legacy-pagination', r'pagination\.Parse\(|pagination\.Params', prod)
    expect_none('no-response-wrappers', r'type (pageResponse|appListResponse|tableListResponse|fieldListResponse|viewListResponse|usersResponse|rolesResponse) struct', prod)
    check_pagination_shapes(prod)
    expect_none('no-duplicated-db-helpers', r'func uniqueConstraint\(|func isNoRows\(', prod)
    expect_none('no-service-mount', r'func \(s \*Service\) Mount\(|func \(s \*Service\) PublicPaths\(', prod)
    expect_none('no-audit-helpers', r'func \(s \*Service\) auditEvent|s\.audit\.Record\(', prod)
    expect_none('no-direct-defaults', r'clock\.System\{\}|idgen\.NewULID\(\)', prod)

    expect_only('path-param-helper', r'chi\.URLParam', prod, 'internal/platform/httpx')
    expect_only('single-db-querier', r'Querier interface', prod, 'internal/platform/db')
    # Only the pagination package may mint a cursor; the old filter excluded any
    # path containing "pagination", so a file printed/pagination_test.go counted
    # as the package too.
    expect_only('single-cursor-codec', r'hmac\.New',
                [p for p in prod if not under(p, 'internal/platform/pagination/')],
                'internal/platform/pagination')

    check_structural(prod, tests)

    all_files = prod + tests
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
