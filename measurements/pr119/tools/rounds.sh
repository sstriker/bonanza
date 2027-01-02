#!/bin/bash
# rounds.sh <first> <last>: per round, run both scenarios for all variants, interleaved.
cd /home/user/bench
for r in $(seq $1 $2); do tools/drive.sh edit $r; tools/drive.sh incarnation $r; echo "ROUND $r DONE $(date -u +%T)"; done
echo ALLDONE
