#!/bin/bash
# Adapted from tools/graphlet-replay/replay-real.sh.
# usage: replay.sh <worktree name: baseline|p92> <results file> <graph1,graph2,...> <variant>...
W=$1; RESULTS=$2; P=$3; shift 3
D=/tmp/claude-0/s/202318017199/scratchpad/distdir
cd /home/user/bench92/$W
for v in "$@"; do
  timeout 3500 /root/.local/bin/bazel --output_base=/home/user/bench92/ob_$W test --distdir=$D --disk_cache=/home/user/bench92/dc //pkg/model/evaluation:evaluation_test --test_env=BONANZA_REPLAY_GRAPHS=$P --test_env=BONANZA_REPLAY_VARIANTS=$v --test_filter='TestRecursiveComputerReplay$' --test_arg=-test.v --test_output=all --cache_test_results=no --test_timeout=3400 2>&1 | grep -E "REPLAY|FAILED|panic|error:|TIMEOUT|fatal|killed" | sed 's/.*REPLAY/REPLAY/' | tee -a "$RESULTS"
done
echo REPLAYDONE
