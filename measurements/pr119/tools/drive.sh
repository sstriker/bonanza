#!/bin/bash
# drive.sh <scenario> <run>...: interleave M, A (= M again, the A/A control) and P, rotating the order.
cd /home/user/bench; S=$1; shift
for r in "$@"; do
  case $((r % 3)) in 0) O="M P A";; 1) O="P A M";; 2) O="A M P";; esac
  for v in $O; do
    b=$v; [ $v = A ] && b=M
    python3 -u tools/run.py $S $v $PWD/bin/$b $r
  done
done
echo DRIVER DONE $S
