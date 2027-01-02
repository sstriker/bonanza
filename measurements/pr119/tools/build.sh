#!/bin/bash
# build.sh <worktree> <name>: build the demo cluster with Bazel, and copy it out of the output base.
set -eu
W=/home/user/bench/$1; cd $W
/home/user/bench/tools/bazel --output_base=/home/user/bench/ob_$1 build --distdir=/tmp/distdir --disk_cache=/home/user/bench/dc //deployments/demo:demo //cmd/bonanza_bazel
G=/home/user/bench/bin/$2; rm -rf $G; mkdir -p $G
cp -L bazel-bin/deployments/demo/demo $G/; cp -rL bazel-bin/deployments/demo/demo.runfiles $G/; cp -L bazel-bin/cmd/bonanza_bazel/bonanza_bazel_/bonanza_bazel $G/
echo BUILT $2
