#!/bin/bash
# M and B with the same raised GC target. OFF: no GC below 2 GiB.
cd /home/user/bench; A=("M g400" "B g400" "B off" "M off")
for r in 1 2 3 4 5 6; do for i in 0 1 2 3; do set -- ${A[$(( (i+r-1) % 4 ))]}
  if [ $2 = g400 ]; then export GOGC=400; unset GOMEMLIMIT; else export GOGC=off GOMEMLIMIT=2GiB; fi
  ./rungc.sh $1-$2 $PWD/bin/$1 $r globsprof; done; done; echo "gogc end $(date)"
