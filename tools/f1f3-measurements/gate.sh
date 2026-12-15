#!/bin/bash
# MEASUREMENT ONLY. gate.sh <variant> [F3=0|1]: fresh cluster; //cmd/bb_storage cold, edit1, edit2, noop.
set -u
V=$1; export BONANZA_PROTO_F3=${2:-0}
GD=${GATE_DIR:-/home/user/gate}; T=$(cd "$(dirname "$0")" && pwd); export QM_DIR=$GD; export QM_BIN=$GD/bin/$V
O=$GD/results/$V; W=$GD/bb-storage; F=pkg/util/error_logger.go
rm -rf $O; mkdir -p $O
(cd $W && git checkout -q -- $F)
$T/cluster.sh fresh
for step in cold edit1 edit2 noop; do
  case $step in edit1) printf '\nvar _ = "edit1"\n' >> $W/$F ;; edit2) printf '\nvar _ = "edit2"\n' >> $W/$F ;; esac
  timeout 5400 python3 $T/qrun.py $O $step $QM_BIN/bonanza_bazel $W build --keep_going //cmd/bb_storage | cut -c1-300
  python3 $T/settle.py $O $step
done
(cd $W && git checkout -q -- $F)
$T/cluster.sh stop
echo GATEDONE $V
