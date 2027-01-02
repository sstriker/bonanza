#!/bin/bash
# loop.sh <first rep> <last rep> <suite>...: interleaved runs. M2 is the binary of M again (A/A).
# The orders form a Williams square: in 4 reps each variant is in each position, and follows each other variant, once.
cd /home/user/bench; O=("M B B83 M2" "B M2 M B83" "M2 B83 B M" "B83 M M2 B"); a=$1; b=$2; shift 2
for r in $(seq $a $b); do for v in ${O[$(( (r-1) % 4 ))]}; do
  for s in "$@"; do ./run1.sh $v $PWD/bin/${v/M2/M} $r $s; done; done; done
