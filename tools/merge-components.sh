#!/usr/bin/env bash
# Merge each component listed in a components file into the current branch,
# creating one merge commit per component. See README.md.
#
# Line format:  name|remote|ref|expected-sha-prefix-or-head|label[|mode]
#   mode "merge" (default): git merge --no-ff.
#   mode "tip:N":   the merge commit has the component as its second parent,
#                   but its tree is the current branch plus only the last N
#                   commits of the component (cherry-picked). Used when the
#                   older commits are stale copies of components merged
#                   earlier.
#   mode "pick:<sha> <sha> ...": the same, with an explicit list of commits.
#
# Conflicts are resolved by rerere where possible. Generated *.pb.go files
# are never hand-merged: the incoming side is taken, and everything is
# regenerated after the last merge. If fixups/<name>.patch exists, it is
# applied after the merge and amended into the merge commit (semantic fixes
# that do not show up as textual conflicts).
#
# Stops on the first conflict rerere cannot resolve. Resolve it, run
# `scripts/merge-components.sh --continue`-style: `git add` the files,
# commit (for tip/pick modes: rerun with RESUME=1), then rerun with
# START=<next component name>.
set -euo pipefail
list=${1:?components file}
here=$(cd "$(dirname "$0")" && pwd)
fixups=${FIXUPS:-$here/fixups}
start=${START:-}
# Trailers of the generated merge commits.
trailers="Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>"
[[ -n "${CLAUDE_SESSION_URL:-}" ]] && trailers+=$'\n'"Claude-Session: $CLAUDE_SESSION_URL"
skipping=${start:+1}

take_generated() {
  git diff --name-only --diff-filter=U | grep -E '\.pb(\.validate)?\.go$' | while read -r f; do
    git checkout --theirs -- "$f" && git add -- "$f"
  done || true
}
unresolved() { [[ -n "$(git diff --name-only --diff-filter=U)" ]]; }

apply_fixup() {
  local name=$1
  if [[ -f "$fixups/$name.patch" ]]; then
    echo "applying fixup $fixups/$name.patch"
    git apply --index "$fixups/$name.patch"
    git commit -q --amend --no-edit
  fi
}

while IFS='|' read -r name remote ref expect label mode; do
  [[ -z "$name" || "$name" == \#* ]] && continue
  if [[ -n "$skipping" ]]; then
    [[ "$name" == "$start" ]] && skipping=
    continue
  fi
  case "$ref" in
    refs/*) src="$ref" ;;
    *) src="refs/heads/$ref" ;;
  esac
  git fetch -q "$remote" "+$src:refs/wip/$name"
  sha=$(git rev-parse "refs/wip/$name")
  if [[ "$expect" != head && "$sha" != "$expect"* ]]; then
    echo "WARNING: $name is at ${sha:0:8}, expected $expect" >&2
    [[ -n "${STRICT:-}" ]] && exit 1
  fi
  short=${sha:0:8}
  msg="Merge $name ($label @ $short) into wip"
  echo "=== $name ($label @ $short) [${mode:-merge}]"
  case "${mode:-merge}" in
    merge)
      if ! git merge --no-ff --no-edit -m "$msg" -m "$trailers" "$sha"; then
        take_generated
        if unresolved; then
          echo "CONFLICT in $name; resolve, commit, then rerun with START=<next>" >&2
          exit 2
        fi
        git commit --no-edit --cleanup=strip
      fi
      ;;
    tip:*|pick:*)
      if [[ "$mode" == tip:* ]]; then
        commits=$(git rev-list --reverse "$sha~${mode#tip:}..$sha")
      else
        commits=${mode#pick:}
      fi
      base=$(git rev-parse HEAD)
      for c in $commits; do
        if ! git cherry-pick -n "$c"; then
          take_generated
          if unresolved; then
            echo "CONFLICT in $name (cherry-pick of $c); resolve and git add, then commit with:" >&2
            echo "  git cherry-pick --quit; git reset -q --soft \$(git commit-tree \$(git write-tree) -p $base -p $sha -m '$msg')" >&2
            exit 2
          fi
        fi
        git cherry-pick --quit 2>/dev/null || true
      done
      git add -A
      c=$(git commit-tree "$(git write-tree)" -p "$base" -p "$sha" -m "$msg

Only these commits of the component are applied: $(echo $commits | sed 's/\([0-9a-f]\{8\}\)[0-9a-f]*/\1/g').
Its other commits are older copies of components merged earlier, or
are not meant to be merged (see WIP.md).

$trailers")
      git reset -q --soft "$c"
      ;;
    *) echo "unknown mode $mode" >&2; exit 1 ;;
  esac
  apply_fixup "$name"
done < "$list"
