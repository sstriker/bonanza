#!/bin/bash
# fix.sh: compare M, P (#119) and F (#119 with the partial poll fix).
# Restart trials like burst.sh's, then 6 rounds like warm.sh's.
cd /home/user/bench
python3 -u tools/run.py cold M $PWD/bin/M 1 && [ -d snapshot ] || { echo Traceback cold; exit 1; }
O=("M P F" "P F M" "F M P" "M F P" "F P M" "P M F")
for r in $(seq 0 11); do for v in ${O[$((r % 6))]}; do python3 -u tools/burst.py ${v}2 $PWD/bin/$v $r; done; done; echo BURSTDONE
for r in $(seq 0 5); do for v in ${O[$((r % 6))]}; do python3 -u tools/warm.py ${v}2 $PWD/bin/$v $r; done; echo "WARM $r DONE $(date -u +%T)"; done; echo FIXDONE
