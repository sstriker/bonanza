#!/bin/bash
# burst.sh <first> <last>: wait for rounds.sh, then interleave the burst runs.
cd /home/user/bench; while pgrep -f tools/rounds.sh >/dev/null; do sleep 5; done
for r in $(seq $1 $2); do case $((r % 3)) in 0) O="M P A";; 1) O="P A M";; 2) O="A M P";; esac
  for v in $O; do b=$v; [ $v = A ] && b=M; python3 -u tools/burst.py $v $PWD/bin/$b $r; done; done; echo BURSTDONE
