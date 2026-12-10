#!/bin/bash
# Usage: replay-real.sh <graph1,graph2,graph3> <variant>...
# Graph paths must be absolute, as the test runs in the Bazel sandbox.
# Results are appended to $RESULTS (default: replay-real-results.txt next
# to this script).
D=$(cd "$(dirname "$0")" && pwd)
RESULTS=${RESULTS:-$D/replay-real-results.txt}
P=$1; shift
cd "$D/../.."
for v in "$@"; do
  timeout 3500 bazel test //pkg/model/evaluation:evaluation_test --test_env=BONANZA_REPLAY_GRAPHS=$P --test_env=BONANZA_REPLAY_VARIANTS=$v --test_filter='TestRecursiveComputerReplay$' --test_arg=-test.v --test_output=all --cache_test_results=no --test_timeout=3400 2>&1 | grep -E "REPLAY|FAILED|panic|error:|TIMEOUT" | sed 's/.*REPLAY/REPLAY/' | tee -a "$RESULTS"
done
echo REPLAYDONE
