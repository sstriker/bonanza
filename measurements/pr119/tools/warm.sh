#!/bin/bash
# warm.sh <first> <last>: interleave M, A (= M again) and P, using all orders; waits for burst.sh.
cd /home/user/bench; until grep -q BURSTDONE burst.log; do sleep 5; done; sleep 5
python3 -u tools/warm.py snapshot || { echo Traceback snapshot; exit 1; }
O=("M P A" "P A M" "A M P" "P M A" "M A P" "A P M")
for r in $(seq $1 $2); do for v in ${O[$((r % 6))]}; do b=$v; [ $v = A ] && b=M
  python3 -u tools/warm.py $v $PWD/bin/$b $r; done; echo "WARM $r DONE $(date -u +%T)"; done; echo WARMDONE
