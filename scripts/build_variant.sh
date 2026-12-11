#!/bin/bash
# usage: build_variant.sh <name>  (worktree /home/user/bench92/<name>, output base ob_<name>)
set -u
V=$1; cd /home/user/bench92/$V
D=/tmp/claude-0/s/202318017199/scratchpad/distdir
/root/.local/bin/bazel --output_base=/home/user/bench92/ob_$V build --jobs=2 --distdir=$D --disk_cache=/home/user/bench92/dc //deployments/demo:demo //cmd/bonanza_bazel > /home/user/bench92/build_$V.log 2>&1 || { echo "build $V failed"; exit 1; }
G=/home/user/bench92/bin/${2:-$V}; rm -rf $G; mkdir -p $G
cp -L bazel-bin/deployments/demo/demo $G/ && cp -rL bazel-bin/deployments/demo/demo.runfiles $G/ && cp -L bazel-bin/cmd/bonanza_bazel/bonanza_bazel_/bonanza_bazel $G/
echo "built $V"
