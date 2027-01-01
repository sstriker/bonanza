#!/bin/bash
cd /home/user/bench
until grep -q "bonanza end" chain.log; do kill -0 3321 2>/dev/null || { echo "chain.sh died"; break; }; sleep 10; done
echo "abseil extra start $(date)"; ./loop.sh 6 8 abseil; echo "abseil extra end $(date)"
for r in 1 2 3; do for v in M B Bp; do PROF=1 ./runp.sh $v $PWD/bin/$v $r globsprof; done; done
echo "all end $(date)"
