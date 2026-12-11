#!/bin/bash
# pbazel.sh <workspace dir> <bazel args...>
# Patched Bazel 9.3.3 (value digests in `dump --skyframe=deps`) in its own output base.
# env: OB (output base, default refgraphs/ob_<workspace name>), BAZEL (binary)
R=/home/user/bench92/refgraphs; W=$1; shift
OB=${OB:-$R/ob_$(basename $W)}
cd $W && exec ${BAZEL:-$R/bazel-patch/bazel-9.3.3-valuedigest} --output_base=$OB --host_jvm_args=-Dskyframe.dump.sha=true "$@"
