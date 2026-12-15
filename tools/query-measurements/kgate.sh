#!/bin/bash
# MEASUREMENT ONLY. kgate.sh <outdir> [runs] [phases]: the gate of step K3. Control (the tree before K1) and
# candidate alternate, each with the same instrumentation; every experiment of kg.sh, <runs> times (default 3).
set -u
D=$(cd "$(dirname "$0")" && pwd)
O=$1; RUNS=${2:-3}; PHASES=${3:-A K B F C}
Q=${QM_DIR:-/home/user/qm}
for r in $(seq 1 $RUNS); do
  for v in control cand; do
    $D/kg.sh $Q/bin-$v $O/$v.$r $v "$PHASES"
  done
done
echo KGATEDONE
