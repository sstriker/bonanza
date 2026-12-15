#!/bin/bash
# MEASUREMENT ONLY. step1.sh <outdir> [runs] [phases]: the step 1 gate. Control (the tree before the step) and
# candidate alternate, each with the same instrumentation; every experiment of variant.sh, <runs> times (default 3).
set -u
D=$(cd "$(dirname "$0")" && pwd)
O=$1; RUNS=${2:-3}; PHASES=${3:-A B C}
Q=${QM_DIR:-/home/user/qm}
for r in $(seq 1 $RUNS); do
  for v in control cand; do
    $D/variant.sh $Q/bin-$v $O/$v.$r "$PHASES"
  done
done
echo STEP1DONE
