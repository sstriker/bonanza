#!/bin/bash
# usage: run_bazel.sh <bazel args...>   env: BAZEL (binary, default stock 9.3.3), OB (output base), STARTUP (startup options)
R=/home/user/bench92/refgraphs
cd $R/bb-storage && exec ${BAZEL:-/root/.local/bin/bazel} --output_base=${OB:-$R/ob} $STARTUP "$@"
