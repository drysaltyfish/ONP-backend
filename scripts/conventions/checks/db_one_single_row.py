"""db.One reads one row; a value-free db.One is a set read in disguise."""
from .. import runner

NAME = 'db-one-single-row'
NAMES = (NAME,)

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
def run(ctx):
    found = runner.hits(ctx.prod, r'_\s*,\s*[^=]*=\s*db\.One\(')
    if len(found) > ctx.budgets.db_one_value_free:
        runner.fail(NAME,
                    '%d db.One calls discard the value (budget %d); '
                    'a list/count/DML result uses db.Classify'
                    % (len(found), ctx.budgets.db_one_value_free), found)
        return
    runner.ok(NAME, '(%d <= %d value-free db.One calls; only down)' % (
        len(found), ctx.budgets.db_one_value_free))
