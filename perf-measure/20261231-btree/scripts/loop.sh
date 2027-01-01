#!/bin/bash
# loop.sh <first rep> <last rep> <suite>...: interleaved runs; the order of variants rotates per rep. M2 is main again (A/A).
cd /home/user/bench; V=(M S Sp M2 B Bp); a=$1; b=$2; shift 2
for r in $(seq $a $b); do for i in 0 1 2 3 4 5; do v=${V[$(( (i*5 + r) % 6 ))]}
  for s in "$@"; do ./run1.sh $v $PWD/bin/${v/M2/M} $r $s; done; done; done
