#!/bin/bash
cd /home/user/bench
echo "loop start $(date)"; ./loop.sh 1 8 stress abseil; echo "loop end $(date)"
for r in 1 2 3; do for v in M B; do PROF=1 ./runp.sh $v $PWD/bin/$v $r globsprof; done; done
echo "all end $(date)"
