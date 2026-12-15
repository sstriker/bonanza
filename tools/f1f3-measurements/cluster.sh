#!/bin/bash
# MEASUREMENT ONLY. cluster.sh start|stop|fresh   (fresh = stop, wipe state, start)
# QM_BIN: directory holding demo and demo.runfiles (copied from bazel-bin).
set -u
D=$(cd "$(dirname "$0")" && pwd)
Q=${QM_DIR:-/home/user/gate}; G=${QM_BIN:?set QM_BIN}; S=/root/bonanza_demo
# Processes are selected by executable path, so that only the cluster's own processes are stopped.
pids() { for p in /proc/[0-9]*; do e=$(readlink $p/exe 2>/dev/null) || continue; case "$e" in "$G"/*) echo ${p#/proc/};; esac; done; }
stop() { P=$(pids); [ -n "$P" ] && kill $P 2>/dev/null; for i in $(seq 1 30); do [ -z "$(pids)" ] && break; sleep 1; done
  P=$(pids); [ -n "$P" ] && kill -9 $P 2>/dev/null; sleep 1; fusermount -u $S/bonanza_worker_mount 2>/dev/null; umount $S/bonanza_worker_mount 2>/dev/null; true; }
start() {
  nohup setsid $D/run_cluster.sh $G >> $Q/cluster.log 2>&1 < /dev/null & disown
  for i in $(seq 1 90); do curl -s --noproxy '*' -m 2 -o /dev/null http://127.0.0.1:9980/metrics && curl -s --noproxy '*' -m 2 -o /dev/null http://127.0.0.1:9981/metrics && break; sleep 1; done
  sleep 10; echo "cluster up: $(pids | wc -l) processes ($G)"; }
case $1 in
  stop) stop;;
  start) start;;
  fresh) stop; rm -rf $S; start;;
esac
