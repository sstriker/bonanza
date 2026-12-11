#!/bin/bash
# usage: build_proto.sh <variant>   builds the p92 worktree as checked out (default output base) into bin/<variant>
set -u
V=$1; cd /home/user/bench92/p92
D=/tmp/claude-0/s/202318017199/scratchpad/distdir
/root/.local/bin/bazel build --jobs=3 --distdir=$D //deployments/demo:demo //cmd/bonanza_bazel > /home/user/bench92/build_$V.log 2>&1 || { echo "build $V failed"; tail -30 /home/user/bench92/build_$V.log; exit 1; }
G=/home/user/bench92/bin/$V; rm -rf $G; mkdir -p $G
cp -L bazel-bin/deployments/demo/demo $G/ && cp -rL bazel-bin/deployments/demo/demo.runfiles $G/ && cp -L bazel-bin/cmd/bonanza_bazel/bonanza_bazel_/bonanza_bazel $G/
/root/.local/bin/bazel shutdown >/dev/null 2>&1
echo "built $V $(git rev-parse --short HEAD) $(du -sh $G | cut -f1)"
