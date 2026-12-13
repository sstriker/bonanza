#!/usr/bin/env bash
# Regenerate generated code after merging, from the root of the workspace.
#
# Runs bb-storage's reformat tool (go mod tidy, gazelle, gofumpt,
# clang-format, *.pb.go), and then corrects two things it gets wrong for
# this repository:
#
# - It deletes the BUILD.bazel files of directories containing .proto
#   files before running gazelle, which drops their hand-written
#   "# gazelle:go_proto_compilers" directives. Those BUILD files are
#   restored.
# - It only regenerates the *.pb.go files of go_proto_library targets,
#   not those of go_pr_library targets (.pr files).
#
# All *.pb.go files are then regenerated from the restored BUILD files.
# The tool's last step (copying go:embed'ed files) may fail on
# directories; that does not affect the result.
set -uo pipefail
bazel run @com_github_buildbarn_bb_storage//tools:reformat || echo "reformat tool exited with $?, continuing" >&2
set -e

for f in $(git diff --name-only -- '*BUILD.bazel'); do
  d=$(dirname "$f")
  if compgen -G "$d/*.proto" >/dev/null || compgen -G "$d/*.pr" >/dev/null; then
    git checkout -- "$f"
  fi
done

module=$(sed -n 's/^module //p' go.mod)
find bazel-bin/ -path "*${module}*" -name '*.pb.go' -delete 2>/dev/null || true
find . -path './bazel-*' -prune -o -name '*.pb.go' -print0 | xargs -0 rm -f
bazel build --output_groups=go_generated_srcs --remote_download_regex='.*\.pb\.go$' \
  $(bazel query --output=label 'kind("go_proto_library|go_pr_library", //...)')
find -L bazel-bin/ -path "*${module}*" -name '*.pb.go' | while read -r f; do
  cat "$f" > "$(echo "$f" | sed -e "s|.*/${module}/||")"
done
