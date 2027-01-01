#!/bin/bash
cd /home/user/bench
echo "loop start $(date)"; ./loop.sh 1 5 stress abseil; echo "loop end $(date)"; ./loop.sh 1 1 bonanza; echo "bonanza end $(date)"
