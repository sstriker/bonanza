#!/bin/bash
# MEASUREMENT ONLY. Step 8 gate runs: control = step 1 on #92 (bin-pr92), candidate = closure nodes on #92 (bin-c8).
set -u
B=/home/user/bonanza/tools/query-measurements; WS=/tmp/claude-0/s/337924288414/scratchpad/ws; O=/home/user/qm/out-step8
export QM_DIR=/home/user/qm
BBS=/home/user/qm/bb-storage; F=pkg/util/BUILD.bazel
U='//pkg/... - //doc/... + //internal/... + //cmd/... except filter("_container", //cmd/...)'
edit() { sed -i 's|^    name = "util",$|    name = "util",\n    tags = ["qm-edit"],|' $BBS/$F; }
revert() { (cd $BBS && git checkout -q -- $F); }
run() { o=$1; shift; timeout 5400 python3 $B/qrun.py $O/$o "$@" 2>&1 | tail -1 | cut -c1-120; }
revert
for v in control cand; do
  case $v in control) export QM_BIN=/home/user/qm/bin-pr92;; cand) export QM_BIN=/home/user/qm/bin-c8;; esac
  BZ=$QM_BIN/bonanza_bazel
  $B/cluster.sh fresh
  i=0
  for q in "deps(//:a)" "deps(//:top)" "rdeps(//..., //:a)" "rdeps(//..., //sub:y)" "deps(//...)" "deps(//:d)" "rdeps(//:top, //:e)" "deps(//:a, 1)" "deps(//sub:z + //:x)"; do
    run $v/cyc c$i $BZ $WS/cyc query "$q"; i=$((i+1))
  done
  $B/cluster.sh fresh
  run $v/bbs q1.cold $BZ $BBS query 'deps(//cmd/bb_storage)'
  run $v/bbs q1.again $BZ $BBS query 'deps(//cmd/bb_storage)'
  run $v/bbs q1.new $BZ $BBS query 'deps(//cmd/bb_storage - //doc/...)'
  run $v/bbs q2.new $BZ $BBS query --noimplicit_deps "rdeps($U, //pkg/blobstore:blobstore)"
  run $v/bbs qu.new $BZ $BBS query --noimplicit_deps "deps($U)"
  edit; run $v/bbs q1.edit $BZ $BBS query 'deps(//cmd/bb_storage)'; revert
  run $v/bbs q1.again2 $BZ $BBS query 'deps(//cmd/bb_storage)'
  $B/cluster.sh stop
  for o in $O/$v/*/; do python3 $B/analyze.py $o > /dev/null; done
done
export QM_BIN=/home/user/qm/bin-c8
for w in bbs63:150 bon68:150; do
  QM_PROFILE_SECONDS=${w#*:} $B/scale.sh $WS/${w%:*} $O/cand-scale/${w%:*} "A" 2>&1 | cut -c1-100
  python3 $B/analyze.py $O/cand-scale/${w%:*} > /dev/null
done
echo STEP8DONE
