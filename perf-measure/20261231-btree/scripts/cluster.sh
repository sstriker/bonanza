#!/bin/bash
# cluster.sh start <binary dir> <log> [keep]: launch the demo cluster (empty storage unless "keep")
# cluster.sh stop
B=/home/user/bench; R=$B/run; ST=$R/bonanza_demo
case $1 in
start)
  [ -f $R/pgid ] && { echo "cluster already running"; exit 1; }
  [ "${4:-}" = keep ] || rm -rf $ST; mkdir -p $R
  HOME=$R RUNFILES_DIR=$2/demo.runfiles setsid $2/demo > $3 2>&1 < /dev/null &
  echo $! > $R/pgid
  for i in $(seq 1 120); do [ -S $ST/bonanza_scheduler_clients.sock ] && [ -S $ST/bonanza_storage_frontend.sock ] && grep -q "$ST/bonanza_worker_mount" /proc/mounts && curl -s --noproxy '*' -o /dev/null http://127.0.0.1:9980/metrics && break; sleep 0.5; done
  [ $i -lt 120 ] || { echo "cluster did not come up"; tail -5 $3; exit 1; }
  sleep 30;; # the builder and workers register with the scheduler only on a retry; 2 s was sometimes too short
stop)
  P=$(cat $R/pgid); kill -TERM -- -$P; for i in $(seq 1 40); do kill -0 $P 2>/dev/null || break; sleep 0.5; done
  # The storage processes are in process groups of their own, but in the session of the launcher.
  pkill -KILL -s $P; sleep 0.5; umount $ST/bonanza_worker_mount 2>/dev/null; rm -f $R/pgid; true;;
esac
