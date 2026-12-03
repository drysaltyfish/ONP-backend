#!/usr/bin/env python3
"""Mechanical convention gate for the ONP backend: entry point only.

Every check here replaced a grep the team ran by hand during refactor-01..06.
The checks fall into two families:

* spelling checks (`no-service-fail`, `no-legacy-pagination`, ...): a named
  identifier must not reappear. They are still grep, but the name is the
  convention, so a rename is a review decision, not an accident.
* structural checks (`no-bare-handlers`, `no-page-literals`,
  `tx-rollback-owner`, `single-construction-site`): a shape is forbidden
  regardless of the names involved. These catch the defect when a slice invents
  a new name for it, which is how the earlier review findings were missed.

The code lives next to this file: conventions/runner.py owns what every check
shares and conventions/checks/<name>.py owns one check each, registered in
conventions/registry.py. This file stays the entry point because the Makefile,
.github/workflows/ci.yml and the docs call this exact path.

Run it locally with `make conventions` (or `py scripts/check_conventions.py`
where make is absent); CI runs the same script.
"""
import sys
from pathlib import Path

# The gate must leave the working tree clean: writing __pycache__ under scripts/
# would add untracked files to every agent's git status, and this repository has
# no __pycache__ ignore rule (.gitignore is outside this ticket's write scope).
# Re-importing these small modules costs milliseconds; a dirty tree costs a review.
sys.dont_write_bytecode = True

# Running as a script already puts this directory on sys.path[0]; resolve it
# explicitly so an IDE or `python -m` from another directory imports the same
# package instead of disagreeing with the gate.
sys.path.insert(0, str(Path(__file__).resolve().parent))

from conventions import registry, runner

# errs.Internal( is the generic constructor. Its count is a ratchet: a new
# server-fault source must name itself (IO / Codec / Port) instead.
#
# M2-20a froze the measured count: 26. It only shrinks from here; a new site
# must name its source instead of raising this number (scripts/check_ratchets.py
# fails a commit that raises any of these three budgets).
INTERNAL_TOTAL_BUDGET = 26

# A call site that invents the cause (errs.Internal(fmt.Errorf(...)) /
# errs.Internal(errors.New(...))) names no source: the reason is fabricated
# where the fault is classified, so it can be neither mapped to IO/Codec/Port
# nor explained later. New code wraps an existing error or uses a named
# constructor; the residual count only shrinks.
#
# M2-20a froze the measured count: 8.
INVENTED_INTERNAL_CAUSE_BUDGET = 8

# db.One is the single-row read; list reads, counts and DML results go through
# db.Classify, because a failed set read is not resource.not_found. The tell of
# a value-free use is discarding the value, which is what the gate counts. The
# total only shrinks: the sites still there are slices that have not moved yet.
#
# M2-20a froze the measured count: 87 value-free sites, all of them under
# internal/, which ticket 20a may not edit. This budget has zero headroom: the
# next commit that touches any of these call sites must lower it, and no commit
# may raise it (scripts/check_ratchets.py rejects a raise). Clearing one site to
# freeze at 86 is left to the ticket that owns internal/.
DB_ONE_VALUE_FREE_BUDGET = 87

# The three numbers above stay in this file on purpose: scripts/check_ratchets.py
# reads them from this path by name, so moving them into the check modules would
# mean teaching the ratchet guard a new path in the same commit that rewrites the
# gate. The entry point passes them down; the checks never read the constants.
BUDGETS = runner.Budgets(
    internal_total=INTERNAL_TOTAL_BUDGET,
    invented_cause=INVENTED_INTERNAL_CAUSE_BUDGET,
    db_one_value_free=DB_ONE_VALUE_FREE_BUDGET,
)


def main():
    """Run every registered check; 0 means green, 1 means a convention broke."""
    return runner.main(BUDGETS, registry.CHECKS)


if __name__ == '__main__':
    sys.exit(main())
