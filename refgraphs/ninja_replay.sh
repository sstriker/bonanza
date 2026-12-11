#!/bin/bash
# ninja_replay.sh <git dir> <build dir> <head commit> <commits back> <out tsv> <ninja targets...>
# Builds HEAD~N, then each first-parent commit up to HEAD in order, and records per commit the number of build
# steps Ninja ran (restat and deps log included) and the wall time. For comparison with the Bazel replay.
G=$1; B=$2; H=$3; N=$4; OUT=$5; shift 5
echo -e "step\tcommit\tdate\tsteps_run\twall_s" > $OUT
i=0
for c in $(git -C $G rev-list --first-parent --reverse -n $((N+1)) $H); do
  git -C $G checkout -qf --detach $c || break
  s=$(date +%s)
  n=$(ninja -C $B -j4 "$@" 2>&1 | grep -cE '^\[[0-9]+/[0-9]+\]')
  echo -e "$(printf 's%02d' $i)\t${c:0:12}\t$(git -C $G log -1 --format=%cI $c)\t$n\t$(( $(date +%s)-s ))" | tee -a $OUT
  i=$((i+1))
done
git -C $G checkout -qf --detach $H
