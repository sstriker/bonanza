#!/bin/bash
# build.sh <variant>...: builds demo cluster and client, copies to bin/<variant>
set -u
for V in "$@"; do cd /home/user/bench/$V
/tmp/bin/bazel --output_base=/home/user/bench/ob build --distdir=/tmp/distdir --disk_cache=/home/user/bench/dc //deployments/demo //cmd/bonanza_bazel > /home/user/bench/build_$V.log 2>&1 || { echo "build $V failed"; tail -30 /home/user/bench/build_$V.log; exit 1; }
G=/home/user/bench/bin/$V; rm -rf $G; mkdir -p $G
cp -L bazel-bin/deployments/demo/demo $G/ && cp -rL bazel-bin/deployments/demo/demo.runfiles $G/ && cp -L bazel-bin/cmd/bonanza_bazel/bonanza_bazel_/bonanza_bazel $G/
echo "built $V $(git rev-parse --short HEAD)"; tail -4 /home/user/bench/build_$V.log; done
