"""Rule for testing which conditions of select() match."""

def _expect_matching_impl(ctx):
    if ctx.attr.actual != ctx.attr.expected:
        fail("conditions %s match, while %s were expected" % (ctx.attr.actual, ctx.attr.expected))
    return []

_expect_matching = rule(
    implementation = _expect_matching_impl,
    attrs = {
        "actual": attr.string_list(),
        "expected": attr.string_list(),
    },
)

def expect_matching(name, conditions, expected):
    """Fails analysis if the conditions that match differ from the expected ones."""
    actual = []
    for condition in conditions:
        actual += select({
            condition: [condition],
            "//conditions:default": [],
        })
    _expect_matching(
        name = name,
        actual = actual,
        expected = expected,
    )
