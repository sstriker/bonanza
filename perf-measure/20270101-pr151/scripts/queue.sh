#!/bin/bash
# queue.sh <file>: each line "<label> <resident> <awaiting> <rep> <workload> [VAR=value ...]" (variables for run1.sh);
# B* runs bin/B, others bin/L. Skips finished runs.
B=/home/user/m151; export RESULTS=${RESULTS:-$B/results.tsv}; touch $RESULTS
while read -r L RK AK N W X; do [ -z "$L" ] && continue
  case "$X" in *COLDONLY*) D=cold;; *) D=edit;; esac
  grep -qP "^$W\t$D\t$L\t$N\t0\t" $RESULTS && continue
  case $L in B*) G=$B/bin/B;; *) G=$B/bin/L;; esac
  env $X $B/scripts/run1.sh $L $G $RK $AK $N $W < /dev/null; done < $1
echo QUEUEDONE
