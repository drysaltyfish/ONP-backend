"""No package declares its own paging request or response shape.

pagination owns both shapes of a paginated list: Form on the way in and
Page[T] on the way out. Before refactor-07 every slice kept its own copy (four
PageParams, audit.Page, audit.AlertPage) and a name enumeration could not see a
fifth one under a new name. These checks are structural: they read the
declarations instead of a fixed list of names.

Both names share one pass over the production files, which is why they live in
one module: the form copy and the envelope copy are two answers to one question.
"""
import re

from .. import runner

NAME_FORM = 'no-pagination-form-copies'
NAME_ENVELOPE = 'no-pagination-envelope-copies'
NAMES = (NAME_FORM, NAME_ENVELOPE)


def struct_blocks(paths):
    """Yield (path, line number, type name, body lines) per type X struct {."""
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


def run(ctx):
    """Fail when a package declares its own paging request or response shape.

    A duplicate is found by shape, not by name: the gate that enumerated
    wrapper names let a new copy through, so the response check looks for the
    envelope's three wire members (items, total, next_cursor) under any type
    name, and the request check refuses the PageParams name outright.
    """
    forms = []
    envelopes = []
    for path, lineno, name, body in struct_blocks(ctx.prod):
        relative = runner.rel(path)
        if relative.startswith('internal/platform/pagination/'):
            continue
        if name == 'PageParams':
            forms.append((path, lineno, 'type PageParams struct'))
            continue
        tags = '\n'.join(body)
        if carries(tags, 'items') and carries(tags, 'total') and carries(tags, 'next_cursor'):
            envelopes.append((path, lineno, 'type %s struct' % name))
    if forms:
        runner.fail(NAME_FORM,
                    'services take pagination.Form; no package may declare PageParams', forms)
    else:
        runner.ok(NAME_FORM)
    if envelopes:
        runner.fail(NAME_ENVELOPE,
                    'services return pagination.Page[T]; no package may declare the envelope again',
                    envelopes)
    else:
        runner.ok(NAME_ENVELOPE)
