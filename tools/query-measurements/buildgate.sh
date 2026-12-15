#!/bin/bash
# MEASUREMENT ONLY. Build gate: //cmd/bb_storage cold, no-op, after the edit; control (step 1 + #92) and candidate (closure nodes + #92).
set -u
B=/home/user/bonanza/tools/query-measurements; O=/home/user/qm/out-step8/build
export QM_DIR=/home/user/qm
BBS=/home/user/qm/bb-storage; F=pkg/util/BUILD.bazel
edit() { sed -i 's|^    name = "util",$|    name = "util",\n    tags = ["qm-edit"],|' $BBS/$F; }
revert() { (cd $BBS && git checkout -q -- $F); }
plat() { (cd $BBS && sed -i "s|@platforms//os:osx|@platforms//os:linux|; s|@platforms//cpu:aarch64|@platforms//cpu:x86_64|" tools/platforms/BUILD.bazel); }
unplat() { (cd $BBS && git checkout -q -- tools/platforms/BUILD.bazel); }
run() { o=$1; shift; timeout 5400 python3 $B/qrun.py $O/$o "$@" 2>&1 | tail -1 | cut -c1-120; }
revert; plat
for v in control cand; do
  case $v in control) export QM_BIN=/home/user/qm/bin-pr92;; cand) export QM_BIN=/home/user/qm/bin-c8;; esac
  BZ=$QM_BIN/bonanza_bazel
  $B/cluster.sh fresh
  run $v build.cold $BZ $BBS build --keep_going //cmd/bb_storage
  run $v build.noop $BZ $BBS build --keep_going //cmd/bb_storage
  edit; run $v build.edit $BZ $BBS build --keep_going //cmd/bb_storage; revert
  $B/cluster.sh stop
  python3 $B/analyze.py $O/$v > /dev/null
done
unplat
echo BUILDGATEDONE
