#!/bin/bash
# loop5.sh <first rep> <last rep>: interleaved runs of M, F and M2 (A/A). Rounds 1-6 form a balanced set of orders
# (each variant twice in each position, following each other variant equally often); 7 and 8 repeat the first two.
cd /home/user/bench; O=("M F M2" "M2 F M" "F M2 M" "M M2 F" "M2 M F" "F M M2")
for r in $(seq $1 $2); do for v in ${O[$(( (r-1) % 6 ))]}; do
  for s in stress abseil; do ./rungc.sh $v $PWD/bin/${v/M2/M} $r $s; done
done; done; touch loop5.done
