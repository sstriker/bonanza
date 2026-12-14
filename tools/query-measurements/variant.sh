#!/bin/bash
# MEASUREMENT ONLY. variant.sh <bindir> <outdir> [phases]: every experiment of the step 1 gate, once, for one tree.
# Phases (default "A B C D"):
#  A  cold, repeat, edit: fresh cluster; Q1 cold; Q1 again; edit; Q1; Q1 again.
#  B  new queries on a warm tree: fresh; QU without implicit deps; Q1 (with implicit deps, after QU without);
#     Q1..Q4 and QU as new queries ("- //doc/..." added); output formats as new queries; one query per operator;
#     queries over targets that form cycles.
#  C  build: fresh; //cmd/bb_storage cold; again (no-op); Q1 after the build; edit; build again.
#  D  step 0 only: cold QU without implicit deps (peak heap).
set -u
D=$(cd "$(dirname "$0")" && pwd)
BIN=$1; O=$2; PHASES=${3:-A B C D}
Q=${QM_DIR:-/home/user/qm}; W=$Q/bb-storage; BZ=$BIN/bonanza_bazel; F=pkg/util/BUILD.bazel
export QM_BIN=$BIN
mkdir -p $O
edit() { sed -i 's|^    name = "util",$|    name = "util",\n    tags = ["qm-edit"],|' $W/$F; grep -c qm-edit $W/$F >/dev/null; }
revert() { (cd $W && git checkout -q -- $F); }
# bb-storage's execution platform is macOS/arm64; the worker here is linux/x86_64. Builds only.
plat() { (cd $W && sed -i "s|@platforms//os:osx|@platforms//os:linux|; s|@platforms//cpu:aarch64|@platforms//cpu:x86_64|" tools/platforms/BUILD.bazel); }
unplat() { (cd $W && git checkout -q -- tools/platforms/BUILD.bazel); }
run() { timeout 5400 python3 $D/qrun.py $O "$1" $BZ $W "${@:2}" 2>&1 | tail -1 | cut -c1-160; }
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
B)
  $D/cluster.sh fresh
  run B.warm.qu query --noimplicit_deps "deps($U)"
  run B.warm.q1 query "$Q1"
  run B.nq.q1 query "deps(//cmd/bb_storage - //doc/...)"
  run B.nq.q3 query "kind(go_library, deps(//cmd/bb_storage - //doc/...))"
  run B.nq.q4 query "deps(//cmd/bb_storage - //doc/..., 2)"
  run B.nq.q2 query --noimplicit_deps "rdeps($(UX //doc/...), //pkg/blobstore:blobstore)"
  run B.nq.qu query --noimplicit_deps "deps($(UX //doc/...))"
  # Output formats, each as a new query, so that the expansion is evaluated as well.
  run B.out.q1.label query "deps(//cmd/bb_storage - //patches/...)"
  run B.out.q1.label_kind query --output=label_kind "deps(//cmd/bb_storage - //patches/grpc/...)"
  run B.out.q1.build query --output=build "deps(//cmd/bb_storage - //patches/protobuf/...)"
  run B.out.qu.label query --noimplicit_deps "deps($(UX //patches/...))"
  run B.out.qu.label_kind query --noimplicit_deps --output=label_kind "deps($(UX //patches/grpc/...))"
  run B.out.qu.build query --noimplicit_deps --output=build "deps($(UX //patches/protobuf/...))"
  # One query per operator of the unit tests.
  i=0
  for q in "//pkg/util/..." "//pkg/util:all" "//pkg/util:*" "filter('blobstore', //pkg/...)" "kind(go_library, //pkg/...)" \
           "attr(visibility, public, //pkg/util:all)" "attr(testonly, 1, //pkg/...)" "labels(deps, //cmd/bb_storage)" \
           "labels(visibility, //pkg/util:all)" "tests(//pkg/util/...)" "siblings(//pkg/util)" "some(//pkg/...)" \
           "visible(//cmd/bb_storage, //pkg/util/...)" "rdeps(//cmd/... except filter(\"_container\", //cmd/...), //pkg/util, 1)" \
           "deps(//cmd/bb_storage) intersect //pkg/blobstore/..." "deps(//cmd/bb_storage) except //pkg/..." \
           "let v = //pkg/util in deps(\$v)" "deps(//pkg/util, 1)" "rdeps(//pkg/..., //pkg/util)" "kind(rule, deps(//pkg/util))" \
           "rules(//pkg/util:all)" "tag(manual, //...)" "executables(//cmd/...)" "packages(deps(//pkg/util))" \
           "deps(//cmd/bb_storage:bb_storage_container)"; do
    run B.op.$i query "$q"; i=$((i+1))
  done
  # Targets whose dependencies form cycles (qmcycle/ in the bb-storage tree).
  run B.cyc.0 query "deps(//qmcycle:a)"
  run B.cyc.1 query "deps(//qmcycle:a, 2)"
  run B.cyc.2 query "rdeps(//qmcycle/..., //qmcycle:a)"
  run B.cyc.3 query "rdeps(//qmcycle/..., //qmcycle/sub:y, 1)"
  run B.cyc.4 query "deps(//qmcycle:d)"
  run B.cyc.5 query --output=build "deps(//qmcycle/...)";;
C)
  plat; $D/cluster.sh fresh
  run C.build.cold build --keep_going //cmd/bb_storage
  run C.build.noop build --keep_going //cmd/bb_storage
  run C.q1.after_build query "$Q1"
  edit; run C.build.edit build --keep_going //cmd/bb_storage
  revert; unplat;;
D)
  $D/cluster.sh fresh
  run D.qu.cold query --noimplicit_deps "deps($U)";;
esac; done
$D/cluster.sh stop
echo VARIANTDONE $O
