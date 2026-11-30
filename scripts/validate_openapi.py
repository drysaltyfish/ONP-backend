#!/usr/bin/env python3
"""Validate docs/api/openapi.yaml: YAML syntax, $ref integrity, operation completeness."""
import sys
from pathlib import Path

try:
    import yaml
except ModuleNotFoundError:
    sys.exit("PyYAML is required: pip install pyyaml")

SPEC = Path(__file__).resolve().parents[1] / 'docs' / 'api' / 'openapi.yaml'
HTTP_METHODS = {'get', 'post', 'put', 'patch', 'delete'}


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