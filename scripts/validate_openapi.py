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