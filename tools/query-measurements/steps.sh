#!/bin/bash
# MEASUREMENT ONLY. steps.sh <bindir> <outdir> <phases>: the checks of the gates of steps 2 to 6 of the
# query design that variant.sh does not cover, once, for one tree.
# Phases:
#  N  Q2 as a new query on a warm tree (step 4): fresh; QU without implicit deps; Q2 as a new query.
#  P2 step 2: fresh; QU without implicit deps (warm tree); allpaths(a, b) and rdeps(deps(a), b) for two pairs;
#     somepath as 10 new queries; allpaths, somepath and same_pkg_direct_rdeps as new queries, each next to
#     deps of its first argument as a new query.
#  P3 step 3: loadfiles and buildfiles for three targets.
#  P6 step 6: --order_output=full of Q1 as 10 new queries; with --noimplicit_deps; of the cycle graph;
#     somepath with the default order; proto and streamed_proto output.
set -u
D=$(cd "$(dirname "$0")" && pwd)
BIN=$1; O=$2; PHASES=$3
Q=${QM_DIR:-/home/user/qm}; W=$Q/bb-storage; BZ=$BIN/bonanza_bazel
export QM_BIN=$BIN
mkdir -p $O
run() { timeout 5400 python3 $D/qrun.py $O "$1" $BZ $W "${@:2}" 2>&1 | tail -1 | cut -c1-160; }
U='//pkg/... + //internal/... + //cmd/... except filter("_container", //cmd/...)'
UX() { echo "//pkg/... - $1 + //internal/... + //cmd/... except filter(\"_container\", //cmd/...)"; }
# Packages that are not on the paths of interest. Subtracting them from //cmd/bb_storage yields a query
# that is new, but has the same result.
X=(//cmd/bb_copy/... //cmd/partition_ephemeral_disks/... //cmd/sync_jwks_to_configmap/... //doc/... //patches/...
   //tools/... //internal/... //pkg/jmespath/... //pkg/zstd/... //pkg/random/...)
for P in $PHASES; do case $P in
N)
  $D/cluster.sh fresh
  run N.warm.qu query --noimplicit_deps "deps($U)"
  run N.nq.q2 query --noimplicit_deps "rdeps($(UX //doc/...), //pkg/blobstore:blobstore)";;
P2)
  $D/cluster.sh fresh
  run P2.warm.qu query --noimplicit_deps "deps($U)"
  # New queries: each next to deps() of its first argument, as a new query.
  run P2.nq.deps_a query "deps(//cmd/bb_storage - ${X[0]})"
  run P2.nq.allpaths1 query "allpaths(//cmd/bb_storage - ${X[1]}, //pkg/blobstore:blobstore)"
  run P2.nq.somepath1 query "somepath(//cmd/bb_storage - ${X[2]}, //pkg/util:util)"
  run P2.nq.deps_u query "deps(//pkg/util:util - ${X[0]})"
  run P2.nq.spdr query "same_pkg_direct_rdeps(//pkg/util:util - ${X[1]})"
  # allpaths(a, b) == rdeps(deps(a), b), for two pairs.
  run P2.allpaths.blobstore query "allpaths(//cmd/bb_storage, //pkg/blobstore:blobstore)"
  run P2.rdeps.blobstore query "rdeps(deps(//cmd/bb_storage), //pkg/blobstore:blobstore)"
  run P2.allpaths.util query "allpaths(//cmd/bb_storage, //pkg/util:util)"
  run P2.rdeps.util query "rdeps(deps(//cmd/bb_storage), //pkg/util:util)"
  # somepath as 10 new queries. Printed in label order before step 6, and in path order after.
  for i in 0 1 2 3 4 5 6 7 8 9; do
    run P2.somepath.$i query "somepath(//cmd/bb_storage - ${X[$i]}, //pkg/blobstore:blobstore)"
  done;;
P3)
  $D/cluster.sh fresh
  for t in //cmd/bb_storage //pkg/blobstore:blobstore //pkg/util:util; do
    n=$(echo $t | tr -c 'a-z0-9_\n' '_')
    run P3.loadfiles.$n query "loadfiles($t)"
    run P3.buildfiles.$n query "buildfiles($t)"
  done;;
P6)
  $D/cluster.sh fresh
  for i in 0 1 2 3 4 5 6 7 8 9; do
    run P6.full.$i query --order_output=full "deps(//cmd/bb_storage - ${X[$i]})"
  done
  run P6.full.noimplicit query --order_output=full --noimplicit_deps "deps(//cmd/bb_storage)"
  run P6.deps.noimplicit query --order_output=deps --noimplicit_deps "deps(//cmd/bb_storage)"
  run P6.full.cyc_a query --order_output=full "deps(//qmcycle:a)"
  run P6.full.cyc_all query --order_output=full "deps(//qmcycle/...)"
  run P6.somepath.auto query "somepath(//cmd/bb_storage, //pkg/blobstore:blobstore)"
  run P6.somepath.cyc query "somepath(//qmcycle:a, //qmcycle/sub:y)"
  run P6.streamed_proto query --output=streamed_proto "deps(//cmd/bb_storage)"
  run P6.proto query --output=proto "deps(//cmd/bb_storage)"
  run P6.label query "deps(//cmd/bb_storage)";;
esac; done
$D/cluster.sh stop
echo STEPSDONE $O
