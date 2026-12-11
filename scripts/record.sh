#!/bin/bash
# Adapted from tools/graphlet-replay/realgraph.sh for this container's self-host setup.
# usage: record.sh <name> <variant-bin-dir> <workspace> <target> <edit-file> [steps...]
set -u
N=$1; G=$2; W=$3; T=$4; F=$5; shift 5
STEPS=${*:-cold edit1 edit2 noop}
SP=/tmp/claude-0/s/202318017199/scratchpad; SH=$SP/selfhost
KEYS=/home/user/bench92/p92/deployments/demo
D=/home/user/bench92/graphs/$N; S=/root/bonanza_demo
rm -rf $D; mkdir -p $D/dump
stop_cluster() {
  pkill -f "$G/demo"
  for i in $(seq 1 30); do pgrep -f "$G/demo" > /dev/null || break; sleep 1; done
  pkill -9 -f "$G/demo"
  sleep 1; fusermount -u $S/bonanza_worker_mount 2>/dev/null; true
}
bn() { (cd $W && exec $G/bonanza_bazel build \
  --remote_cache=unix://$S/bonanza_storage_frontend.sock \
  --remote_executor=unix://$S/bonanza_scheduler_clients.sock \
  --remote_encryption_seed=3njt9k7EEh+PgsV5Y14XNtJfSTQrWcdiYBdEvJCuN1s= \
  --remote_executor_builder_pkix_public_key=MCowBQYDK2VuAyEAE+onXE9lGj+1ykKMdYJ7ORbbGvDg6mXwX9H90afmdDI= \
  --remote_executor_fetcher_pkix_public_key=MCowBQYDK2VuAyEA4TFZl07r2DStbhdLuI3C6zU36syOXo0K9WXFOthelW4= \
  --remote_executor_client_private_key=$KEYS/bonanza_bazel.key.pem \
  --remote_executor_client_certificate_chain=$KEYS/bonanza_bazel.cert.pem \
  --repo_platform_exec_pkix_public_key=MCowBQYDK2VuAyEAM6QayAzb9lMiEsUBmrMV3ICThaM5NLGv0QnyC3H9hWw= \
  --repo_platform_os_arch=amd64 --repo_platform_os_name=linux \
  --repo_env=PATH=/usr/local/bin:/usr/local/sbin:/usr/bin:/usr/sbin:/bin:/sbin \
  --repo_env=HTTPS_PROXY=$HTTPS_PROXY --repo_env=GIT_SSL_CAINFO=/root/.ccr/ca-bundle.crt \
  --keep_going $T); }
cpu() { ps -eo times=,args= | awk -v g="$G/" 'index($2,g)==1 {n=split($2,a,"/"); c[a[n]]+=$1} END {for (k in c) printf "%s=%d ", k, c[k]; print ""}'; }
stop_cluster; rm -rf $S
(cd $W && git checkout -q -- $F)
BONANZA_GRAPH_DUMP_DIR=$D/dump nohup setsid $SH/run_cluster.sh $G > $D/cluster.log 2>&1 < /dev/null & disown
for i in $(seq 1 60); do [ "$(pgrep -f "$G/demo" | wc -l)" -ge 11 ] && mount | grep -q bonanza_worker_mount && break; sleep 1; done
sleep 5
for step in $STEPS; do
  case $step in
    edit1) printf '\nvar _ = "edit1"\n' >> $W/$F ;;
    edit2) printf '\nvar _ = "edit2"\n' >> $W/$F ;;
  esac
  start=$(date +%s)
  bn > $D/$step.log 2>&1; rc=$?
  echo "$N $step rc=$rc wall=$(( $(date +%s) - start ))s cpu(cumulative): $(cpu)" | tee -a $D/summary.txt
  sleep 5
  ls -t $D/dump | head -1 > $D/$step.graph
  for p in 9980 9981; do curl -s --noproxy '*' -m 20 http://127.0.0.1:$p/metrics > $D/metrics_${step}_$p.txt; done
done
(cd $W && git checkout -q -- $F)
stop_cluster
grep -c "panic:" $D/cluster.log | sed 's/^/panics in cluster log: /' | tee -a $D/summary.txt
echo RECORDDONE
