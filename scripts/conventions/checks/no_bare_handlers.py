"""A slice never builds http.HandlerFunc by hand: httpx.Endpoint owns that."""
from .. import runner

NAME = 'no-bare-handlers'
NAMES = (NAME,)

# http.HandlerFunc literals are the middleware adapter's business. A slice that
# builds one has bypassed httpx.Endpoint: no typed decode, no error rendering,
# no pagination/If-Match envelope. Middleware files are the documented exception
# (they wrap handlers instead of being handlers).
BARE_HANDLER = r'http\.HandlerFunc\(func'
BARE_HANDLER_ALLOWED = (
    'internal/platform/httpx/',
    'internal/platform/server/',
    'internal/platform/idempotency/',
    'internal/testutil/',
    'internal/configsvc/ratelimit.go',
)


def run(ctx):
    found = runner.hits(ctx.prod, BARE_HANDLER)
    outside = [h for h in found
               if not any(runner.under(h[0], prefix) for prefix in BARE_HANDLER_ALLOWED)]
    if outside:
        runner.fail(NAME,
                    'http.HandlerFunc literal outside the middleware allow-list; use httpx.Endpoint',
                    outside)
        return
    runner.ok(NAME, '(%d allowed hit(s))' % len(found))
