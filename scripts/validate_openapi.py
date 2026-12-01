#!/usr/bin/env python3
"""Validate docs/api/openapi.yaml: YAML syntax, $ref integrity, operation completeness."""
import re
import sys
from pathlib import Path

try:
    import yaml
except ModuleNotFoundError:
    sys.exit("PyYAML is required: pip install pyyaml")

SPEC = Path(__file__).resolve().parents[1] / 'docs' / 'api' / 'openapi.yaml'
HTTP_METHODS = {'get', 'post', 'put', 'patch', 'delete'}

# x-milestone=false marks an operation that the API contract describes but the
# code does not mount yet; x-reason names the milestone and feature point that
# will deliver it (see .scratch/refactor-04-route-table/spec.md, D3/D4).
# Feature ids in FEATURES.md are two to three letters (F-ID-008), so the prefix
# is [A-Z]{2,3} rather than the three letters sketched in the spec.
MILESTONE_REASON = re.compile(r'^M[2-9] · F-[A-Z]{2,3}-[0-9]{3}$')

# x-pagination declares the pagination form a resource implements; see
# docs/adr/0007-pagination-shape.md (D5 of .scratch/refactor-06-pagination).
# "both" is the dual form: the resource serves offset and cursor, and the
# request picks one. "none" is an explicit value, not an absence: a list that
# never reports a total or a cursor (or an operation that is not a list) says
# so instead of leaving the reader to infer it.
PAGINATION_FORMS = ('offset', 'keyset', 'both', 'none')

# The query parameters each form requires and the parameters it forbids: a
# resource that pages by offset cannot honour a cursor, so the contract must
# not advertise one.
PAGINATION_PARAMS = {
    'offset': (('limit', 'offset'), ()),
    'keyset': (('limit', 'cursor'), ('offset',)),
    'both': (('limit', 'offset', 'cursor'), ()),
    'none': ((), ('offset', 'cursor')),
}

# The pagination members the 200 body must document. An offset page reports
# total, a keyset page reports next_cursor, and neither is a substitute for
# the other.
PAGINATION_FIELDS = {
    'offset': (('items', 'total'), ()),
    'keyset': (('items', 'next_cursor'), ('total',)),
    'both': (('items', 'total', 'next_cursor'), ()),
    'none': ((), ('next_cursor',)),
}


def walk(node, refs):
    if isinstance(node, dict):
        for key, value in node.items():
            if key == '$ref' and isinstance(value, str):
                refs.append(value)
            else:
                walk(value, refs)
    elif isinstance(node, list):
        for item in node:
            walk(item, refs)


def resolve(spec, ref):
    if not ref.startswith('#/'):
        return None
    node = spec
    for part in ref[2:].split('/'):
        if not isinstance(node, dict) or part not in node:
            return None
        node = node[part]
    return node


def check_milestones(spec, errors):
    """Gate the x-milestone / x-reason annotations on every operation.

    Three rules:
      1. every operation declares a boolean x-milestone;
      2. x-milestone=false carries x-reason in the form "M<n> · F-XXX-nnn";
      3. x-milestone=true carries no x-reason.
    """
    for path, item in spec.get('paths', {}).items():
        for method, op in item.items():
            if method not in HTTP_METHODS or not isinstance(op, dict):
                continue
            where = method.upper() + ' ' + path
            milestone = op.get('x-milestone')
            reason = op.get('x-reason')
            if not isinstance(milestone, bool):
                errors.append(where + ': x-milestone must be a boolean')
            elif milestone:
                if reason is not None:
                    errors.append(where + ': x-milestone=true must not carry x-reason')
            elif reason is None:
                errors.append(where + ': x-milestone=false requires x-reason')
            elif not isinstance(reason, str) or not MILESTONE_REASON.match(reason):
                errors.append(where + ': x-reason must match ^M[2-9] · F-[A-Z]{2,3}-[0-9]{3}$')


def query_parameters(spec, item, op):
    """Return the query parameter names declared by an operation.

    Path-item parameters apply to every operation below them, so both lists
    count. A $ref is resolved against the document: an unresolved one is
    already reported by the $ref pass, so it is skipped here.
    """
    names = set()
    for param in list(item.get('parameters') or []) + list(op.get('parameters') or []):
        if not isinstance(param, dict):
            continue
        if '$ref' in param:
            param = resolve(spec, param['$ref'])
            if not isinstance(param, dict):
                continue
        if param.get('in') == 'query' and isinstance(param.get('name'), str):
            names.add(param['name'])
    return names


def body_properties(spec, op):
    """Return the property names of the 200 JSON body, or None when unknown.

    None means the response documents no JSON object the check can read (a
    $ref to a non-object schema, an empty body, a non-JSON media type), so the
    pagination members are not verifiable here.
    """
    response = op.get('responses', {}).get('200')
    if not isinstance(response, dict):
        return None
    schema = response.get('content', {}).get('application/json', {}).get('schema')
    if isinstance(schema, dict) and '$ref' in schema:
        schema = resolve(spec, schema['$ref'])
    if not isinstance(schema, dict) or schema.get('type') != 'object':
        return None
    properties = schema.get('properties')
    return set(properties) if isinstance(properties, dict) else set()


def check_pagination(spec, errors):
    """Gate the x-pagination annotation on every operation.

    Four rules:
      1. every operation declares x-pagination, one of offset/keyset/both/none;
      2. the declared form matches the pagination query parameters the request
         documents (offset needs limit+offset, keyset needs limit+cursor, both
         needs all three, none advertises neither offset nor cursor);
      3. the declared form matches the pagination members the 200 body
         documents (offset reports total, keyset reports next_cursor, both
         reports both, none never reports next_cursor);
      4. an operation marked none must not be a paged list in disguise: rule 2
         rejects a list that casts an offset or cursor away, which is the
         silent-degradation bug this annotation exists to prevent.
    """
    for path, item in spec.get('paths', {}).items():
        for method, op in item.items():
            if method not in HTTP_METHODS or not isinstance(op, dict):
                continue
            where = method.upper() + ' ' + path
            form = op.get('x-pagination')
            if form is None:
                errors.append(where + ': missing x-pagination')
                continue
            if form not in PAGINATION_FORMS:
                errors.append(where + ': x-pagination must be one of ' + '|'.join(PAGINATION_FORMS))
                continue
            required, forbidden = PAGINATION_PARAMS[form]
            params = query_parameters(spec, item, op)
            for name in required:
                if name not in params:
                    errors.append(where + ': x-pagination=' + form + ' requires the ' + name + ' parameter')
            for name in forbidden:
                if name in params:
                    errors.append(where + ': x-pagination=' + form + ' must not declare the ' + name + ' parameter')
            required, forbidden = PAGINATION_FIELDS[form]
            properties = body_properties(spec, op)
            if properties is None:
                continue
            for name in required:
                if name not in properties:
                    errors.append(where + ': x-pagination=' + form + ' response must document ' + name)
            for name in forbidden:
                if name in properties:
                    errors.append(where + ': x-pagination=' + form + ' response must not document ' + name)


def main():
    spec = yaml.safe_load(SPEC.read_text(encoding='utf-8'))
    errors = []

    if not str(spec.get('openapi', '')).startswith('3.0'):
        errors.append('openapi must be 3.0.x')
    version = str(spec.get('info', {}).get('version', ''))
    if not version or version.count('.') != 2:
        errors.append('info.version must be semver (x.y.z)')

    refs = []
    walk(spec, refs)
    missing = sorted({r for r in refs if resolve(spec, r) is None})
    errors.extend('unresolved $ref: ' + r for r in missing)

    tag_names = {t['name'] for t in spec.get('tags', [])}
    ops = 0
    for path, item in spec.get('paths', {}).items():
        for method, op in item.items():
            if method not in HTTP_METHODS:
                continue
            ops += 1
            where = method.upper() + ' ' + path
            if not op.get('summary'):
                errors.append(where + ': missing summary')
            if not op.get('responses'):
                errors.append(where + ': missing responses')
            for tag in op.get('tags', []):
                if tag not in tag_names:
                    errors.append(where + ': unknown tag ' + tag)
    check_milestones(spec, errors)
    check_pagination(spec, errors)

    print('paths=%d operations=%d schemas=%d refs=%d' % (
        len(spec.get('paths', {})), ops,
        len(spec.get('components', {}).get('schemas', {})), len(refs)))
    if errors:
        print('FAILED', len(errors), 'issue(s):')
        for err in errors:
            print('  -', err)
        return 1
    print('OK')
    return 0


if __name__ == '__main__':
    sys.exit(main())