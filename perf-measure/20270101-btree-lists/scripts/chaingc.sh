#!/bin/bash
cd /home/user/bench; for r in 1 2 3; do for v in M B B83; do ./rungc.sh $v $PWD/bin/$v $r globsprof; done; done; echo "gc end $(date)"
