#!/bin/bash
# MEASUREMENT ONLY. gate6.sh <outdir>: the schedule behind the gates of steps 1 (re-run), 2, 3, 4 and 6.
# Trees: $Q/bin6-{c0,c1,s2,s3,s4,s6}, all on main 34b0c6cd + #92: c0 = control of step 1, c1 = step 1,
# sN = step N on top of the tree before it.
set -u
D=$(cd "$(dirname "$0")" && pwd)
O=$1; Q=${QM_DIR:-/home/user/qm}
log() { echo "$(date +%T) $*"; }
# Step 1, once: control and candidate, every phase of the step 1 gate.
log c0.1; $D/variant.sh $Q/bin6-c0 $O/c0.1 "A B C"
log c1.1; $D/variant.sh $Q/bin6-c1 $O/c1.1 "A B C"
# Run 1 of the other trees: outputs of every query (B) and the build gate (C).
for t in s2 s3 s4 s6; do log $t.1; $D/variant.sh $Q/bin6-$t $O/$t.1 "B C"; done
# Step-specific checks.
log steps.1
$D/steps.sh $Q/bin6-c1 $O/c1.1 "N"
$D/steps.sh $Q/bin6-s2 $O/s2.1 "P2"
$D/steps.sh $Q/bin6-s3 $O/s3.1 "N P3"
$D/steps.sh $Q/bin6-s4 $O/s4.1 "N"
$D/steps.sh $Q/bin6-s6 $O/s6.1 "P2 P6"
# Runs 2 and 3: the build gate and Q2 as a new query.
for r in 2 3; do
  for t in c1 s2 s3 s4 s6; do log $t.$r; $D/variant.sh $Q/bin6-$t $O/$t.$r "C"; done
  for t in c1 s3 s4; do $D/steps.sh $Q/bin6-$t $O/$t.$r "N"; done
done
log bazelref; $D/bazelref.sh $O/bazel
log GATE6DONE
