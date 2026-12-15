#!/bin/bash
# MEASUREMENT ONLY. kg.sh <bindir> <outdir> <control|cand> [phases]: the experiments of the gate of step K3 of
# docs/query-keep-going.md (§6), once, for one tree. Runs with --keep_going (".kg") only for the candidate.
# Phases (default "A K B F C"):
#  A  queries that do not fail, without the flag: fresh; Q1 cold; repeat; edit; Q1; repeat.
#  K  the same with the flag (candidate): fresh; Q1 cold; repeat; repeat without the flag; edit; Q1; repeat;
#     then the reverse: Q1 without the flag after the edit run with it.
#  B  new queries on a warm tree, each without and with the flag: fresh; warm-up deps(U); then six queries.
#  F  queries that fail today: fresh; each without the flag, then with it, then with it again; then a fresh
#     cluster for deps(//...) cold with the flag.
#  C  build gate: fresh; //cmd/bb_storage cold; no-op; edit; build again.
set -u
D=$(cd "$(dirname "$0")" && pwd)
BIN=$1; O=$2; V=$3; PHASES=${4:-A K B F C}
Q=${QM_DIR:-/home/user/qm}; W=$Q/bb-storage; BZ=$BIN/bonanza_bazel; F=pkg/util/BUILD.bazel
export QM_BIN=$BIN
mkdir -p $O
edit() { sed -i 's|^    name = "util",$|    name = "util",\n    tags = ["qm-edit"],|' $W/$F; grep -c qm-edit $W/$F >/dev/null; }
revert() { (cd $W && git checkout -q -- $F); }
plat() { (cd $W && sed -i "s|@platforms//os:osx|@platforms//os:linux|; s|@platforms//cpu:aarch64|@platforms//cpu:x86_64|" tools/platforms/BUILD.bazel); }
unplat() { (cd $W && git checkout -q -- tools/platforms/BUILD.bazel); }
run() { timeout 5400 python3 $D/qrun.py $O "$1" $BZ $W "${@:2}" 2>&1 | tail -1 | cut -c1-160; }
kg() { [ "$V" = cand ]; }
U='//pkg/... + //internal/... + //cmd/... except filter("_container", //cmd/...)'
UX() { echo "//pkg/... - $1 + //internal/... + //cmd/... except filter(\"_container\", //cmd/...)"; }
Q1='deps(//cmd/bb_storage)'
revert; unplat
for P in $PHASES; do case $P in
A)
  $D/cluster.sh fresh
  run A.q1.cold query "$Q1"
  run A.q1.repeat query "$Q1"
  edit; run A.q1.edit query "$Q1"
  run A.q1.edit_repeat query "$Q1"
  revert;;
K)
  kg || continue
  $D/cluster.sh fresh
  run K.q1.cold.kg query --keep_going "$Q1"
  run K.q1.repeat.kg query --keep_going "$Q1"
  run K.q1.repeat_noflag query "$Q1"
  edit; run K.q1.edit.kg query --keep_going "$Q1"
  run K.q1.edit_repeat_noflag query "$Q1"
  run K.q1.edit_repeat.kg query --keep_going "$Q1"
  revert;;
B)
  $D/cluster.sh fresh
  run B.warm.qu query --noimplicit_deps "deps($U)"
  # Each query is new in each mode: the second set uses other excluded directories, and runs with the flag on
  # the candidate. The control runs both sets without it, so that the same query texts are compared.
  for m in nf kg; do
    if [ $m = kg ]; then X=//patches/...; FL=--keep_going; else X=//doc/...; FL=--nokeep_going; fi
    [ "$V" = control ] && FL=
    run B.nq.q1.$m query $FL "deps(//cmd/bb_storage - $X)"
    run B.nq.qu.$m query $FL --noimplicit_deps "deps($(UX $X))"
    run B.nq.q2.$m query $FL --noimplicit_deps "rdeps($(UX $X), //pkg/blobstore:blobstore)"
    run B.nq.q3.$m query $FL "kind(go_library, deps(//cmd/bb_storage - $X))"
    run B.nq.q4.$m query $FL "deps(//cmd/bb_storage - $X, 2)"
    run B.nq.all.$m query $FL "//... - $X"
  done
  # A run with the flag after a run without it, and the reverse (the control runs both without the flag).
  FL=; kg && FL=--keep_going
  run B.cross.q1.kg query $FL "deps(//cmd/bb_storage - //doc/...)"
  run B.cross.q1.nf query "deps(//cmd/bb_storage - //patches/...)"
  ;;
F)
  $D/cluster.sh fresh
  run F.all.nf query 'deps(//...)'
  run F.all.nf_repeat query 'deps(//...)'
  run F.qui.nf query "deps($U)"
  run F.except.nf query 'deps(//cmd/...) except deps(//pkg/...)'
  if kg; then
    run F.all.kg query --keep_going 'deps(//...)'
    run F.all.kg_repeat query --keep_going 'deps(//...)'
    run F.qui.kg query --keep_going "deps($U)"
    run F.qui.kg_repeat query --keep_going "deps($U)"
    run F.except.kg query --keep_going 'deps(//cmd/...) except deps(//pkg/...)'
    run F.except.kg_repeat query --keep_going 'deps(//cmd/...) except deps(//pkg/...)'
    run F.qu.nq query --noimplicit_deps "deps($(UX //tools/...))"
    run F.all.nf_after_kg query 'deps(//...)'
    $D/cluster.sh fresh
    run F.all.cold.kg query --keep_going 'deps(//...)'
  fi;;
C)
  plat; $D/cluster.sh fresh
  run C.build.cold build //cmd/bb_storage
  run C.build.noop build //cmd/bb_storage
  edit; run C.build.edit build //cmd/bb_storage
  run C.build.edit_noop build //cmd/bb_storage
  revert; unplat;;
esac; done
$D/cluster.sh stop
echo VARIANTDONE $O
