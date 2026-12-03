"""Audit events are written through ports.Auditor, not a per-service helper."""
from .. import runner

NAME = 'no-audit-helpers'
NAMES = (NAME,)


def run(ctx):
    runner.expect_none(NAME, r'func \(s \*Service\) auditEvent|s\.audit\.Record\(', ctx.prod)
