"""A server fault names its source: IO / Codec / Port / Internal."""
import re

from .. import runner

NAME_BUDGET = 'errs-internal-budget'
NAME_CAUSES = 'errs-internal-causes'
NAMES = (NAME_BUDGET, NAME_CAUSES)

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


def run(ctx):
    prod = ctx.prod
    counts = ', '.join(
        '%s: %d' % (name, len(runner.hits(prod, re.escape(name) + r'\(')))
        for name in INTERNAL_ERROR_CONSTRUCTORS)
    raw = [h for h in runner.hits(prod, r'errs\.New\("internal\.error"')
           if runner.rel(h[0]) != 'internal/platform/errs/errors.go']
    unregistered = [h for h in raw if runner.rel(h[0]) not in RAW_INTERNAL_ERROR_SOURCES]
    if unregistered:
        runner.fail(NAME_BUDGET,
                    'a server fault must be built by one of: '
                    + ', '.join(INTERNAL_ERROR_CONSTRUCTORS),
                    unregistered)
        return
    total = len(runner.hits(prod, r'errs\.Internal\('))
    if total > ctx.budgets.internal_total:
        runner.fail(NAME_BUDGET,
                    '%d errs.Internal( sites exceed the ratchet of %d'
                    % (total, ctx.budgets.internal_total),
                    runner.hits(prod, r'errs\.Internal\('))
        return
    runner.ok(NAME_BUDGET,
              '(allowed: %s; errs.Internal: %d <= %d; raw sites registered: %d)' % (
                  counts, total, ctx.budgets.internal_total, len(raw)))
    invented = runner.hits(prod, r'errs\.Internal\((?:fmt\.Errorf|errors\.New)\(')
    if len(invented) > ctx.budgets.invented_cause:
        runner.fail(NAME_CAUSES,
                    '%d errs.Internal(fmt.Errorf|errors.New) sites exceed the ratchet of %d; '
                    'wrap the cause or use IO/Codec/Port'
                    % (len(invented), ctx.budgets.invented_cause), invented)
        return
    runner.ok(NAME_CAUSES, '(%d <= %d invented causes; only down)' % (
        len(invented), ctx.budgets.invented_cause))
    for path, lineno, _ in raw:
        print('info errs-internal-raw (%s [ticket %s])' % (
            runner.rel(path), RAW_INTERNAL_ERROR_SOURCES[runner.rel(path)]))
