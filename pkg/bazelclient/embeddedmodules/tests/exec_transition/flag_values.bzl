"""Rules for testing which build settings propagate into exec configurations."""

load("@bazel_skylib//rules:common_settings.bzl", "BuildSettingInfo")

_FLAGS = [
    Label(":target_scope"),
    Label(":universal_scope"),
]

def _expect_custom_flags_impl(ctx):
    actual = sorted([
        flag.label.name
        for flag in ctx.attr._flags
        if flag[BuildSettingInfo].value == "custom"
    ])
    expected = sorted(ctx.attr.expected)
    if actual != expected:
        fail("flags %s are set, while %s were expected" % (actual, expected))
    return []

# Fails analysis if the flags that are set to "custom" differ from the
# expected ones.
expect_custom_flags = rule(
    implementation = _expect_custom_flags_impl,
    attrs = {
        "expected": attr.string_list(),
        "_flags": attr.label_list(default = _FLAGS),
    },
)

def _set_flags_impl(_settings, _attr):
    return {str(flag): "custom" for flag in _FLAGS}

_set_flags = transition(
    implementation = _set_flags_impl,
    inputs = [],
    outputs = [str(flag) for flag in _FLAGS],
)

def _with_custom_flags_impl(_ctx):
    return []

# Sets all flags to "custom", and configures one dependency for the
# target platform, and one for the exec platform.
with_custom_flags = rule(
    implementation = _with_custom_flags_impl,
    attrs = {
        "exec_dep": attr.label(cfg = "exec"),
        "target_dep": attr.label(),
    },
    cfg = _set_flags,
)
