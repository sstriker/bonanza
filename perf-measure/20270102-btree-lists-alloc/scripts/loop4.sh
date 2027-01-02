#!/bin/bash
# loop4.sh <first rep> <last rep>: interleaved runs of M, A (prototype), B and M2 (A/A), in the orders of a Williams square.
# B is left out of the abseil suite. Appends to gc-globs.tsv and gc.txt.
cd /home/user/bench; O=("M A B M2" "A M2 M B" "M2 B A M" "B M M2 A")
for r in $(seq $1 $2); do for v in ${O[$(( (r-1) % 4 ))]}; do
  ./rungc.sh $v $PWD/bin/${v/M2/M} $r stress
  [ $v = B ] || ./rungc.sh $v $PWD/bin/${v/M2/M} $r abseil
done; done; touch loop4.done
