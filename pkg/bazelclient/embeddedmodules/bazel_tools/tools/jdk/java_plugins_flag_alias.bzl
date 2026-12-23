"""Implementation of a rule that aliases the value of the --plugin flag"""

load("@rules_java//java/common:java_plugin_info.bzl", "JavaPluginInfo")

def _impl(ctx):
    # TODO: Return the plugins provided through --plugin.
    return [JavaPluginInfo(runtime_deps = [])]

java_plugins_flag_alias = rule(
    implementation = _impl,
)
