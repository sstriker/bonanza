#!/usr/bin/env bash
# Rebuild the generated integration branch sstriker/wip from scratch.
#
#   tools/rebuild-wip.sh [--push]
#
# Run from a clone of the fork (github.com/sstriker/bonanza) that has a
# clean working tree. See README.md for what this does and how to update
# the component list.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
push=
[[ "${1:-}" == --push ]] && push=1

FORK=${FORK:-https://github.com/sstriker/bonanza}
UPSTREAM=${UPSTREAM:-https://github.com/bonanzabuild/bonanza}
git remote get-url origin >/dev/null 2>&1 || git remote add origin "$FORK"
git remote get-url upstream >/dev/null 2>&1 || git remote add upstream "$UPSTREAM"

if [[ -n "$(git status --porcelain --untracked-files=no)" ]]; then
  echo "working tree is not clean" >&2
  exit 1
fi

# Commit messages: @SESSION@ is replaced by $CLAUDE_SESSION_URL, or the
# line holding it is dropped if that is unset.
message() {
  if [[ -n "${CLAUDE_SESSION_URL:-}" ]]; then
    sed "s#@SESSION@#$CLAUDE_SESSION_URL#" "$1"
  else
    grep -v '@SESSION@' "$1"
  fi
}

# Install the recorded conflict resolutions.
git config rerere.enabled true
git config rerere.autoupdate true
rrdir="$(git rev-parse --git-common-dir)/rr-cache"
mkdir -p "$rrdir"
cp -R "$here/rr-cache/." "$rrdir/"

# Start from the current upstream main, or from the commit named by
# $BASE (e.g. to rebuild onto the base of the previous rebuild).
git fetch upstream main
base=$(git rev-parse "${BASE:-FETCH_HEAD}")
git checkout -q -B wip "$base"

# One merge commit per component.
"$here/merge-components.sh" "$here/components.txt"

# Commits on top of the merges (e.g. restoring the demo's replicas).
for p in "$here"/post/*.patch; do
  [[ -e "$p" ]] || continue
  git am -q --committer-date-is-author-date "$p"
done

# Regenerate generated code and BUILD files. Requires Bazel; see README.md.
# Sandbox-local edits (e.g. to MODULE.bazel) are reverted before committing.
if [[ -z "${SKIP_REFORMAT:-}" ]]; then
  # LOCAL_PATCH: an optional patch with environment-specific edits that
  # Bazel needs (e.g. to MODULE.bazel); applied only while regenerating.
  [[ -n "${LOCAL_PATCH:-}" ]] && git apply "$LOCAL_PATCH"
  "$here/regenerate.sh"
  [[ -n "${LOCAL_PATCH:-}" ]] && git apply -R "$LOCAL_PATCH"
  if [[ -n "$(git status --porcelain --untracked-files=no)" ]]; then
    git commit -qa -F <(message "$here/regenerate-message.txt")
  fi
fi

# The manifest. WIP.md is maintained on this branch, and updated by hand
# when the component list changes; refresh the date and base below.
sed -e "s/@BASE@/$base/g" -e "s/@DATE@/$(date -u +%Y-%m-%d)/g" "$here/WIP.md.in" > WIP.md
# The upstreaming plan is published unchanged next to the manifest.
cp "$here/UPSTREAMING.md" UPSTREAMING.md
git add WIP.md UPSTREAMING.md
git commit -q -F <(message "$here/manifest-message.txt")

git log --oneline -1
if [[ -n "$push" ]]; then
  old=$(git ls-remote origin refs/heads/sstriker/wip | cut -f1)
  if [[ -n "$old" ]]; then
    git push --force-with-lease="sstriker/wip:$old" origin HEAD:refs/heads/sstriker/wip
  else
    git push origin HEAD:refs/heads/sstriker/wip
  fi
fi
