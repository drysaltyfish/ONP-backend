"""Request decoding goes through httpx, never a per-slice decodeBody/decodeQuery."""
from .. import runner

NAME = 'no-ad-hoc-decoders'
NAMES = (NAME,)


def run(ctx):
    runner.expect_none(NAME, r'func decodeBody\(|func decodeQuery\(', ctx.prod)
