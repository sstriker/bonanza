"""Rules for testing ctx.runfiles(collect_data = ..., collect_default = ...)."""

def _fixture_impl(ctx):
    file = ctx.actions.declare_file(ctx.label.name + ".file")
    ctx.actions.write(file, "")
    runfile = ctx.actions.declare_file(ctx.label.name + ".runfile")
    ctx.actions.write(runfile, "")
    return [DefaultInfo(
        files = depset([file]),
        runfiles = ctx.runfiles(files = [runfile]),
    )]

# A target whose default outputs differ from its runfiles, so that it
# can be observed which of the two end up being collected.
fixture = rule(
    implementation = _fixture_impl,
)

def _check_collected_runfiles_impl(ctx):
    actual = sorted([
        f.basename
        for f in ctx.runfiles(
            collect_data = ctx.attr.collect_data,
            collect_default = ctx.attr.collect_default,
        ).files.to_list()
    ])
    expected = sorted(ctx.attr.expected)
    if actual != expected:
        fail("collected runfiles %s, while %s were expected" % (actual, expected))
    return []

_COMMON_ATTRS = {
    "collect_data": attr.bool(),
    "collect_default": attr.bool(),
    "expected": attr.string_list(),
}

# Fails analysis if the base names of the files collected by
# ctx.runfiles() differ from the expected ones.
check_collected_runfiles = rule(
    implementation = _check_collected_runfiles_impl,
    attrs = _COMMON_ATTRS | {
        "data": attr.label_list(allow_files = True),
        "deps": attr.label_list(allow_files = True),
        "srcs": attr.label_list(allow_files = True),
    },
)

# Like the above, but with "srcs", "deps" and "data" having types other
# than label_list. Such attributes are not collected from.
check_collected_runfiles_other_types = rule(
    implementation = _check_collected_runfiles_impl,
    attrs = _COMMON_ATTRS | {
        "data": attr.label(allow_files = True),
        "deps": attr.label_keyed_string_dict(allow_files = True),
        "srcs": attr.string_list(),
    },
)
