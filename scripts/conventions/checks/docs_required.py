"""Every document the project promises to ship is present."""
from .. import runner

NAME = 'docs-required'
NAMES = (NAME,)

REQUIRED_DOCS = (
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
)


def run(ctx):
    missing = [p for p in REQUIRED_DOCS if not (runner.ROOT / p).is_file()]
    if missing:
        runner.fail(NAME, 'missing required documents',
                    [(runner.ROOT / p, 0, '') for p in missing])
        return
    runner.ok(NAME)
