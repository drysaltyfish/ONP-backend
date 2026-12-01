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


def relative(path):
    return str(path.relative_to(ROOT)).replace('\\', '/')


# Every server fault is built by one of these four named constructors: the name
# is the source of the failure (io / codec / port / internal), so a 500 is
# traceable at its call site and carries its cause into the log
# (docs/agents/persistence.md 3).
INTERNAL_ERROR_CONSTRUCTORS = ('errs.IO', 'errs.Codec', 'errs.Port', 'errs.Internal')

# The old check counted only the literal spelling 'errs.Internal(err)', so
# renaming the parameter escaped it (21 of 56 measured in the M2 review), and
# a site that built the envelope by hand was never counted at all. The
# whitelist below counts the whole constructor family and fails when a site
# builds the internal envelope without naming its source.
#
# Files still building it by hand belong to the ticket that will move them; the
# registry only shrinks.
RAW_INTERNAL_ERROR_SOURCES = {
    'internal/platform/httpx/endpoint.go': '03',
    'internal/platform/httpx/httpx.go': '03',
    'internal/platform/idempotency/idempotency.go': '03',
    'internal/platform/jobs/worker.go': '04',
    'internal/search/http.go': '17',
}

# errs.Internal( is the generic constructor. Its count is a ratchet: a new
# server-fault source must name itself (IO / Codec / Port) instead.
#
# 56 was the count when ticket 10 landed; the merge of ticket 02 (text-cell
# applyText) took it to 57 with one site in internal/collab/text.go that
# re-wraps an already classified store error. That file belongs to ticket 02,
# so it is registered here instead of edited: the follow-up is db.Classify(err)
# (or returning the typed error unchanged), after which this number goes back
# to 56. Never raise it for a new site: name the source instead.
INTERNAL_TOTAL_BUDGET = 57

# A call site that invents the cause (errs.Internal(fmt.Errorf(...)) /
# errs.Internal(errors.New(...))) names no source: the reason is fabricated
# where the fault is classified, so it can be neither mapped to IO/Codec/Port
# nor explained later. New code wraps an existing error or uses a named
# constructor; the residual count only shrinks.
INVENTED_INTERNAL_CAUSE_BUDGET = 38

# db.One is the single-row read; list reads, counts and DML results go through
# db.Classify, because a failed set read is not resource.not_found. The tell of
# a value-free use is discarding the value, which is what the gate counts. The
# total only shrinks: the sites still there are slices that have not moved yet.
DB_ONE_VALUE_FREE_BUDGET = 87


def check_internal_error_constructors(prod):
    counts = ', '.join(
        '%s: %d' % (name, len(hits(prod, re.escape(name) + r'\(')))
        for name in INTERNAL_ERROR_CONSTRUCTORS)
    raw = [h for h in hits(prod, r'errs\.New\("internal\.error"')
           if relative(h[0]) != 'internal/platform/errs/errors.go']
    unregistered = [h for h in raw if relative(h[0]) not in RAW_INTERNAL_ERROR_SOURCES]
    if unregistered:
        fail('errs-internal-budget',
             'a server fault must be built by one of: ' + ', '.join(INTERNAL_ERROR_CONSTRUCTORS),
             unregistered)
        return
    total = len(hits(prod, r'errs\.Internal\('))
    if total > INTERNAL_TOTAL_BUDGET:
        fail('errs-internal-budget',
             '%d errs.Internal( sites exceed the ratchet of %d' % (total, INTERNAL_TOTAL_BUDGET),
             hits(prod, r'errs\.Internal\('))
        return
    print('ok   errs-internal-budget (allowed: %s; errs.Internal: %d <= %d; raw sites registered: %d)' % (
        counts, total, INTERNAL_TOTAL_BUDGET, len(raw)))
    invented = hits(prod, r'errs\.Internal\((?:fmt\.Errorf|errors\.New)\(')
    if len(invented) > INVENTED_INTERNAL_CAUSE_BUDGET:
        fail('errs-internal-budget',
             '%d errs.Internal(fmt.Errorf|errors.New) sites exceed the ratchet of %d; wrap the cause or use IO/Codec/Port'
             % (len(invented), INVENTED_INTERNAL_CAUSE_BUDGET), invented)
        return
    print('ok   errs-internal-causes (%d <= %d invented causes; only down)' % (
        len(invented), INVENTED_INTERNAL_CAUSE_BUDGET))
    for path, lineno, _ in raw:
        print('info errs-internal-raw (%s [ticket %s])' % (
            relative(path), RAW_INTERNAL_ERROR_SOURCES[relative(path)]))


def check_db_one_single_row(prod):
    found = hits(prod, r'_\s*,\s*[^=]*=\s*db\.One\(')
    if len(found) > DB_ONE_VALUE_FREE_BUDGET:
        fail('db-one-single-row',
             '%d db.One calls discard the value (budget %d); a list/count/DML result uses db.Classify'
             % (len(found), DB_ONE_VALUE_FREE_BUDGET), found)
        return
    print('ok   db-one-single-row (%d <= %d value-free db.One calls; only down)' % (
        len(found), DB_ONE_VALUE_FREE_BUDGET))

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
        relative = str(path.relative_to(ROOT)).replace('\\', '/')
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
    expect_only('single-cursor-codec', r'hmac\.New', [p for p in prod if 'pagination' not in str(p)], 'internal/platform/pagination')

    all_files = prod + test_files()
    expect_only('test-auth-adapter', r'X-Test-Tenant', all_files, 'internal/testutil')

    check_internal_error_constructors(prod)
    check_db_one_single_row(prod)
    expect_only('rejection-code-origin', r'errs\.(?:Forbidden|New)\("(?:field\.forbidden|perm\.row_forbidden)"', prod, 'internal/policy')

    if FAILURES:
        print('FAILED %d convention check(s)' % len(FAILURES))
        return 1
    print('OK')
    return 0


if __name__ == '__main__':
    sys.exit(main())
