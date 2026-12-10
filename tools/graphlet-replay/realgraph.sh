#!/bin/bash
# Usage: realgraph.sh <name> <workspace> <target> <edit-file> [VAR=value ...]
# Starts a fresh demo cluster that dumps build graphs, then performs a
# cold build, two edits of <edit-file> and a no-op build of <target>.
# Graphs are written to $OUT/<name> (default: graphlet-replay-out in the
# repository root). The demo cluster is built from this repository.
R=$(cd "$(dirname "$0")/../.." && pwd)
OUT=${OUT:-$R/graphlet-replay-out}
# Where the demo keeps its state (STATE_PATH in deployments/demo/demo.sh).
DEMO=$HOME/bonanza_demo
N=$1; W=$2; T=$3; F=$4; shift 4
B=$R/bazel-bin/cmd/bonanza_bazel/bonanza_bazel_/bonanza_bazel
D=$OUT/$N
rm -rf $D; mkdir -p $D/dump
stop_demo() {
  pkill -f 'deployments/demo/demo' ; pkill -f 'bonanza_(storage_shard|storage_frontend|scheduler|builder|worker|fetcher|browser)_/' ; pkill -f 'bb_runner_/'
  sleep 3
  umount $DEMO/bonanza_worker_mount 2>/dev/null || umount -l $DEMO/bonanza_worker_mount 2>/dev/null
}
stop_demo
rm -rf $DEMO
cd $W
git checkout -q -- $F
env BONANZA_GRAPH_DUMP_DIR=$D/dump "$@" setsid $R/bazel-bin/deployments/demo/demo > $D/demo.log 2>&1 &
for i in $(seq 120); do
  [ -S $DEMO/bonanza_scheduler_clients.sock ] && [ -S $DEMO/bonanza_storage_frontend.sock ] && break
  sleep 1
done
sleep 15
for step in cold edit1 edit2 noop; do
  case $step in
    edit1) printf '\nvar _ = "edit1"\n' >> $F ;;
    edit2) printf '\nvar _ = "edit2"\n' >> $F ;;
  esac
  start=$(date +%s)
  timeout 7200 $B --nohome_rc --bazelrc=bonanza.rc build $T > $D/$step.log 2>&1
  rc=$?
  echo "$N $step rc=$rc wall=$(( $(date +%s) - start ))s" | tee -a $D/summary.txt
  sleep 5
  ls -t $D/dump | head -1 > $D/$step.graph
  # A failed build still yields a usable graph, as long as one was dumped.
  [ $(ls $D/dump | wc -l) -lt $(ls $D/*.graph | wc -l) ] && break
done
git checkout -q -- $F
stop_demo
echo REALGRAPHDONE
