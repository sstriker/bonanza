#!/bin/bash
# MEASUREMENT ONLY. bazelref.sh <outdir>: reference outputs of Bazel 9.3.3 for the gates of steps 3 and 6,
# on the same bb-storage tree. Run while the demo cluster is stopped.
set -u
O=$1; Q=${QM_DIR:-/home/user/qm}; W=$Q/bb-storage
mkdir -p $O
bq() { n=$1; shift; (cd $W && bazelisk --nohome_rc --bazelrc=$Q/bazelref/bazelrc query "$@" > $O/$n.out 2> $O/$n.err; echo "$n exit $?" >> $O/exit.txt); }
for t in //cmd/bb_storage //pkg/blobstore:blobstore //pkg/util:util; do
  n=$(echo $t | tr -c 'a-z0-9_\n' '_')
  bq loadfiles.$n "loadfiles($t)"
  bq buildfiles.$n "buildfiles($t)"
done
bq full.q1 --order_output=full "deps(//cmd/bb_storage)"
bq full.q1.noimplicit --order_output=full --noimplicit_deps "deps(//cmd/bb_storage)"
bq full.cyc_a --order_output=full "deps(//qmcycle:a)"
bq full.cyc_all --order_output=full "deps(//qmcycle/...)"
bq somepath.auto "somepath(//cmd/bb_storage, //pkg/blobstore:blobstore)"
bq somepath.cyc "somepath(//qmcycle:a, //qmcycle/sub:y)"
bq allpaths.blobstore "allpaths(//cmd/bb_storage, //pkg/blobstore:blobstore)"
bq label.q1 "deps(//cmd/bb_storage)"
echo BAZELREFDONE
