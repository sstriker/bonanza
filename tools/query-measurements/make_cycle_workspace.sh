#!/bin/bash
# MEASUREMENT ONLY. make_cycle_workspace.sh <dir>: writes the workspace of step8.sh whose targets form cycles.
set -eu
mkdir -p "$1/rules" "$1/sub" "$1/zz"; cd "$1"
cat > MODULE.bazel <<'EOF'
module(name = "qmcyc")
EOF
cat > rules/BUILD.bazel <<'EOF'
EOF
cat > rules/defs.bzl <<'EOF'
def _impl(ctx):
    return []

n = rule(
    implementation = _impl,
    attrs = {"deps": attr.label_list(allow_files = True)},
)
EOF
cat > BUILD.bazel <<'EOF'
load("//rules:defs.bzl", "n")

package(default_visibility = ["//visibility:public"])

exports_files(["f1", "f2"])

n(name = "a", deps = [":b", "f1"])
n(name = "b", deps = [":a", "//sub:c"])
n(name = "d", deps = [":d"])
n(name = "x", deps = ["//sub:c", ":e"])
n(name = "e", deps = ["f2"])
n(name = "top", deps = [":a", ":x", ":d", ":e"])
EOF
cat > sub/BUILD.bazel <<'EOF'
load("//rules:defs.bzl", "n")

package(default_visibility = ["//visibility:public"])

n(name = "c", deps = ["//:b", ":y"])
n(name = "y", deps = [])
n(name = "z", deps = [":y"])
EOF
cat > zz/BUILD.bazel <<'EOF'
load("//rules:defs.bzl", "n")

n(name = "a")
EOF
