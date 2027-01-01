load("@bazel_skylib//rules:common_settings.bzl", "BuildSettingInfo")

def _simple_impl(ctx):
    return [BuildSettingInfo(value = ctx.build_setting_value)]

_bool_flag = rule(
    implementation = _simple_impl,
    build_setting = config.bool(flag = True),
    needs = [],
)

_int_flag = rule(
    implementation = _simple_impl,
    build_setting = config.int(flag = True),
    needs = [],
)

_label_list_flag = rule(
    implementation = _simple_impl,
    build_setting = config.label_list(flag = True),
    needs = [],
)

_string_dict_flag = rule(
    implementation = _simple_impl,
    build_setting = config.string_dict(flag = True),
    needs = [],
)

_string_list_flag = rule(
    implementation = _simple_impl,
    build_setting = config.string_list(flag = True),
    needs = [],
)

_repeatable_string_list_flag = rule(
    implementation = _simple_impl,
    build_setting = config.string_list(flag = True, repeatable = True),
    needs = [],
)

def _string_impl(ctx):
    if ctx.attr.values and ctx.build_setting_value not in ctx.attr.values:
        fail("value '%s' is not one of %s" % (ctx.build_setting_value, ctx.attr.values))
    return [BuildSettingInfo(value = ctx.build_setting_value)]

_string_flag = rule(
    implementation = _string_impl,
    attrs = {
        "values": attr.string_list(),
    },
    build_setting = config.string(flag = True),
    needs = [],
)

# Build settings corresponding to Bazel's native command line options.
# When transitioning to an exec configuration, these only retain their
# values if the exec transition propagates them explicitly. Achieve this
# by giving all of them scope "target". The only exception is --define,
# which is propagated separately.

def bool_flag(**kwargs):
    _bool_flag(scope = "target", **kwargs)

def int_flag(**kwargs):
    _int_flag(scope = "target", **kwargs)

def label_list_flag(**kwargs):
    _label_list_flag(scope = "target", **kwargs)

def string_dict_flag(**kwargs):
    _string_dict_flag(scope = "target", **kwargs)

def string_list_flag(**kwargs):
    _string_list_flag(scope = "target", **kwargs)

def repeatable_string_list_flag(**kwargs):
    _repeatable_string_list_flag(scope = "target", **kwargs)

def string_flag(**kwargs):
    _string_flag(scope = "target", **kwargs)

def label_flag(**kwargs):
    native.label_flag(scope = "target", **kwargs)

# Aliases of build settings that are provided by other modules. The
# command line flag parser is generated from the BUILD file without
# loading other modules, meaning that the type of the build setting needs
# to be part of the name of the function that is called.

def bool_flag_alias(name, actual, visibility = None):
    native.alias(
        name = name,
        actual = actual,
        visibility = visibility,
    )

def string_flag_alias(name, actual, visibility = None):
    native.alias(
        name = name,
        actual = actual,
        visibility = visibility,
    )
